/*
Copyright 2026 Digitalis.IO.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"strings"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	digitalisiov1beta1 "digitalis.io/vals-operator/apis/digitalis.io/v1beta1"
	dmetrics "digitalis.io/vals-operator/metrics"
	"digitalis.io/vals-operator/vault"
)

var _ = Describe("DbSecret deletion", func() {
	const ns = "dbsecret-deletion"
	ctx := context.Background()

	BeforeEach(func() {
		err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
	})

	// deleteDbSecret creates a DbSecret that names a Secret carrying a lease,
	// deletes the DbSecret and runs the finalizer.
	deleteDbSecret := func(name string, owned bool) (*digitalisiov1beta1.DbSecret, *corev1.Secret) {
		dbSecret := &digitalisiov1beta1.DbSecret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: ns, Finalizers: []string{"dbsecret.digitalis.io/finalizer"}},
			Spec: digitalisiov1beta1.DbSecretSpec{
				SecretName: name + "-creds",
				Vault:      digitalisiov1beta1.DbVaultConfig{Mount: "cass000", Role: "readonly"},
			},
		}
		Expect(k8sClient.Create(ctx, dbSecret)).To(Succeed())

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name + "-creds", Namespace: ns,
				Annotations: map[string]string{leaseIdLabel: "AbCdEf123"}},
			StringData: map[string]string{"password": "original"},
		}
		if owned {
			Expect(controllerutil.SetControllerReference(dbSecret, secret, scheme.Scheme)).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		Expect(k8sClient.Delete(ctx, dbSecret)).To(Succeed())
		rec := &DbSecretReconciler{Client: k8sClient, Log: logf.Log.WithName("test"), Ctx: ctx}
		_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dbSecret)})
		Expect(err).NotTo(HaveOccurred())
		return dbSecret, secret
	}

	// No backend is configured here, so an attempt to revoke a lease fails and is
	// recorded in the revocation error metric.
	revocationAttempted := func(dbSecret *digitalisiov1beta1.DbSecret) bool {
		return dmetrics.DbSecretRevokationError.Delete(
			prometheus.Labels{"secret": dbSecret.Name, "namespace": dbSecret.Namespace})
	}

	It("keeps a Secret the DbSecret does not own", func() {
		dbSecret, secret := deleteDbSecret("unowned", false)

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		Expect(secret.DeletionTimestamp).To(BeNil())
		Expect(secret.Data).To(HaveKeyWithValue("password", []byte("original")))
		Expect(revocationAttempted(dbSecret)).To(BeFalse(), "the lease belongs to someone else")

		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(dbSecret), dbSecret)
		Expect(errors.IsNotFound(err)).To(BeTrue(), "the DbSecret itself is gone")
	})

	It("deletes the Secret the DbSecret owns and revokes its lease", func() {
		dbSecret, secret := deleteDbSecret("owned", true)

		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)
		Expect(errors.IsNotFound(err)).To(BeTrue(), "the Secret is gone")
		Expect(revocationAttempted(dbSecret)).To(BeTrue())

		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(dbSecret), dbSecret)
		Expect(errors.IsNotFound(err)).To(BeTrue(), "the DbSecret itself is gone")
	})
})

var _ = Describe("DbSecret naming a Secret it does not own", func() {
	It("is refused before the lease is touched or credentials are requested", func() {
		const ns = "dbsecret-unowned"
		ctx := context.Background()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "creds", Namespace: ns,
			Annotations: map[string]string{leaseIdLabel: "AbCdEf123", leaseDurationLabel: "3600", expiresOnLabel: "1"},
		}}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		dbSecret := &digitalisiov1beta1.DbSecret{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ns},
			Spec: digitalisiov1beta1.DbSecretSpec{
				SecretName: secret.Name,
				Renew:      true,
				Vault:      digitalisiov1beta1.DbVaultConfig{Mount: "cass000", Role: "readonly"},
			},
		}
		Expect(k8sClient.Create(ctx, dbSecret)).To(Succeed())

		var logged strings.Builder
		log := funcr.New(func(_, args string) { logged.WriteString(args + "\n") }, funcr.Options{})
		rec := &DbSecretReconciler{Client: k8sClient, Log: log, Ctx: ctx}
		_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dbSecret)})

		Expect(err).To(MatchError(ContainSubstring("is not owned by DbSecret other")))
		Expect(logged.String()).NotTo(ContainSubstring("Revoking lease"))
		Expect(logged.String()).NotTo(ContainSubstring("Lease on secret no longer valid"), "the backend was asked about the lease")
		resourceVersion := secret.ResourceVersion
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		Expect(secret.ResourceVersion).To(Equal(resourceVersion), "the Secret is unchanged")
	})

	It("does not take over a Secret created since it was read", func() {
		const ns = "dbsecret-race"
		ctx := context.Background()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: ns},
			StringData: map[string]string{"password": "original"},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())

		dbSecret := dbSecretFixture(ns, "cass000", "readonly")
		dbSecret.Spec.SecretName = secret.Name
		rec := &DbSecretReconciler{Client: k8sClient, Scheme: scheme.Scheme, Log: logf.Log.WithName("test"), Ctx: ctx}
		creds := vault.VaultDbSecret{LeaseId: "cass000/creds/readonly/AbCdEf123", LeaseDuration: 3600, Username: "u", Password: "p"}

		err := rec.upsertSecret(dbSecret, creds, nil)
		Expect(errors.IsAlreadyExists(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		Expect(secret.Data).To(HaveKeyWithValue("password", []byte("original")))
		Expect(secret.OwnerReferences).To(BeEmpty())
	})
})

var _ = Describe("DbSecret that owns its Secret", func() {
	It("is not refused, and its credentials are updated in place", func() {
		const ns = "dbsecret-owned"
		ctx := context.Background()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		dbSecret := dbSecretFixture(ns, "cass000", "readonly")
		dbSecret.UID = ""
		Expect(k8sClient.Create(ctx, dbSecret)).To(Succeed())
		rec := &DbSecretReconciler{Client: k8sClient, Scheme: scheme.Scheme, Log: logf.Log.WithName("test"), Ctx: ctx}
		creds := vault.VaultDbSecret{LeaseId: "cass000/creds/readonly/AbCdEf123", LeaseDuration: 3600, Username: "u", Password: "first"}
		Expect(rec.upsertSecret(dbSecret, creds, nil)).To(Succeed())

		// The lease lookup fails without a backend, so the reconcile goes on to
		// request new credentials: it got past the ownership check.
		_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dbSecret)})
		Expect(err).To(MatchError(ContainSubstring("no secrets backend configured")))

		secret, err := rec.getSecret(dbSecret.Name, ns)
		Expect(err).NotTo(HaveOccurred())
		creds.Password = "second"
		Expect(rec.upsertSecret(dbSecret, creds, secret)).To(Succeed())
		secret, err = rec.getSecret(dbSecret.Name, ns)
		Expect(err).NotTo(HaveOccurred())
		Expect(secret.Data).To(HaveKeyWithValue("password", []byte("second")))
	})
})
