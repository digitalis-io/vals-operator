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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	digitalisiov1beta1 "digitalis.io/vals-operator/apis/digitalis.io/v1beta1"
	dmetrics "digitalis.io/vals-operator/metrics"
)

func dbSecretFixture(namespace, mount, role string) *digitalisiov1beta1.DbSecret {
	return &digitalisiov1beta1.DbSecret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: namespace,
			UID:       types.UID("db-secret-uid"),
		},
		Spec: digitalisiov1beta1.DbSecretSpec{
			Vault: digitalisiov1beta1.DbVaultConfig{Mount: mount, Role: role},
		},
	}
}

func TestLeaseIdSuffix(t *testing.T) {
	tests := []struct {
		name    string
		leaseId string
		want    string
		wantErr bool
	}{
		{"vault format", "cass000/creds/readonly/AbCdEf123", "AbCdEf123", false},
		{"extra segments", "team/cass000/creds/readonly/AbCdEf123", "AbCdEf123", false},
		{"too few segments", "creds/readonly", "", true},
		{"no separator", "AbCdEf123", "", true},
		{"trailing separator", "cass000/creds/readonly/", "", true},
		{"empty", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := leaseIdSuffix(tt.leaseId)
			if (err != nil) != tt.wantErr {
				t.Fatalf("leaseIdSuffix(%q) error = %v, wantErr %v", tt.leaseId, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("leaseIdSuffix(%q) = %q, want %q", tt.leaseId, got, tt.want)
			}
		})
	}
}

func TestLeaseIdFor(t *testing.T) {
	sDef := dbSecretFixture("apps", "cass000", "readonly")

	t.Run("rebuilds the full lease id", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{leaseIdLabel: "AbCdEf123"},
			},
		}
		want := "cass000/creds/readonly/AbCdEf123"
		if got := leaseIdFor(sDef, secret); got != want {
			t.Errorf("leaseIdFor() = %q, want %q", got, want)
		}
	})

	t.Run("empty when the secret carries no lease", func(t *testing.T) {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
		if got := leaseIdFor(sDef, secret); got != "" {
			t.Errorf("leaseIdFor() = %q, want empty", got)
		}
	})

	t.Run("empty when the secret is nil", func(t *testing.T) {
		if got := leaseIdFor(sDef, nil); got != "" {
			t.Errorf("leaseIdFor() = %q, want empty", got)
		}
	})
}

// TestRevokeLeaseGuard covers the guard clause only: a named secret must get
// past it and reach the backend call. The inverted form of this condition meant
// leases were never revoked on delete or on rotation.
func TestRevokeLeaseGuard(t *testing.T) {
	r := &DbSecretReconciler{}
	sDef := dbSecretFixture("apps", "cass000", "readonly")

	t.Run("returns nil for a nil secret", func(t *testing.T) {
		if err := r.revokeLease(sDef, nil); err != nil {
			t.Errorf("revokeLease() with nil secret = %v, want nil", err)
		}
	})

	t.Run("returns nil for an unnamed secret", func(t *testing.T) {
		if err := r.revokeLease(sDef, &corev1.Secret{}); err != nil {
			t.Errorf("revokeLease() with unnamed secret = %v, want nil", err)
		}
	})

	t.Run("does not skip a named secret without a lease id", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "apps"},
		}
		// Past the guard, a named secret with no lease id is an error rather than a
		// silent no-op. Anything else means the guard swallowed it again.
		if err := r.revokeLease(sDef, secret); err == nil {
			t.Error("revokeLease() with a named secret returned nil, want an error: the guard clause skipped it")
		}
	})
}

func TestOwnedByDbSecret(t *testing.T) {
	sDef := dbSecretFixture("apps", "cass000", "readonly")

	t.Run("accepts a secret it owns", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "creds",
				Namespace:       "apps",
				OwnerReferences: []metav1.OwnerReference{{UID: sDef.GetUID()}},
			},
		}
		if err := ownedByDbSecret(sDef, secret); err != nil {
			t.Errorf("ownedByDbSecret() = %v, want nil", err)
		}
	})

	t.Run("rejects an unowned secret", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "someone-elses", Namespace: "apps"},
		}
		if err := ownedByDbSecret(sDef, secret); err == nil {
			t.Error("ownedByDbSecret() = nil, want an error for a secret owned by nobody")
		}
	})

	t.Run("rejects a secret owned by something else", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "someone-elses",
				Namespace:       "apps",
				OwnerReferences: []metav1.OwnerReference{{UID: types.UID("another-uid")}},
			},
		}
		if err := ownedByDbSecret(sDef, secret); err == nil {
			t.Error("ownedByDbSecret() = nil, want an error for a secret owned by another resource")
		}
	})
}

func TestIsVaultRefAllowed(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		mount     string
		role      string
		spec      string
		wantErr   bool
	}{
		{
			name: "no allowlist permits anything well formed", namespace: "apps",
			mount: "cass000", role: "readonly", wantErr: false,
		},
		{
			name: "path separator in mount is rejected", namespace: "apps",
			mount: "cass000/creds/admin", role: "readonly", wantErr: true,
		},
		{
			name: "path separator in role is rejected", namespace: "apps",
			mount: "cass000", role: "../admin", wantErr: true,
		},
		{
			name: "empty mount is rejected", namespace: "apps",
			mount: "", role: "readonly", wantErr: true,
		},
		{
			name: "format is checked even with no allowlist", namespace: "apps",
			mount: "cass000/creds/admin", role: "readonly", spec: "", wantErr: true,
		},
		{
			name: "permitted mount and role", namespace: "team-a",
			mount: "database", role: "team-a",
			spec: "team-a=ref+vault://database/creds/team-a", wantErr: false,
		},
		{
			name: "role outside the allowlist is rejected", namespace: "team-a",
			mount: "database", role: "team-b",
			spec: "team-a=ref+vault://database/creds/team-a", wantErr: true,
		},
		{
			name: "allowlist for another namespace does not apply", namespace: "team-b",
			mount: "database", role: "team-a",
			spec: "team-a=ref+vault://database/creds/team-a", wantErr: true,
		},
		{
			name: "wildcard entry applies to every namespace", namespace: "team-c",
			mount: "shared", role: "readonly",
			spec: "*=ref+vault://shared", wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &DbSecretReconciler{BackendAuthorizer: mustAuthorizer(t, tt.spec)}
			err := r.isVaultRefAllowed(dbSecretFixture(tt.namespace, tt.mount, tt.role))
			if (err != nil) != tt.wantErr {
				t.Errorf("isVaultRefAllowed(%s/%s in %s) error = %v, wantErr %v",
					tt.mount, tt.role, tt.namespace, err, tt.wantErr)
			}
		})
	}
}

// expireTimes returns the vals_operator_dbsecret_expire_time series of a
// namespace, keyed by secret name.
func expireTimes(t *testing.T, namespace string) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(dmetrics.DbSecretExpireTime)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("Gather() = %v", err)
	}
	got := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["namespace"] == namespace {
				got[labels["secret"]] = metric.GetGauge().GetValue()
			}
		}
	}
	return got
}

// TestDbSecretExpireTimeMetric covers a DbSecret whose Secret already exists, as
// it is after an operator restart: the metric has to be there without new
// credentials, follow a lease renewal, and go away with the DbSecret.
func TestDbSecretExpireTimeMetric(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"lease_id": "cass000/creds/readonly/AbCdEf123", "lease_duration": 3600, "renewable": true}`)
	}))
	defer backend.Close()
	t.Setenv("BAO_ADDR", "")
	t.Setenv("VAULT_ADDR", backend.URL)
	t.Setenv("VAULT_TOKEN", "test")

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, digitalisiov1beta1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	sDef := dbSecretFixture("expire-metric", "cass000", "readonly")
	sDef.Spec.SecretName = "creds"
	sDef.Spec.Renew = true
	expiresOn := time.Now().Unix() + 600
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "creds",
			Namespace: sDef.Namespace,
			Annotations: map[string]string{
				leaseIdLabel:       "AbCdEf123",
				leaseDurationLabel: "3600",
				expiresOnLabel:     strconv.FormatInt(expiresOn, 10),
			},
		},
	}

	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sDef, secret).Build()
	r := &DbSecretReconciler{Client: c, Scheme: scheme, Ctx: ctx, Log: ctrl.Log}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sDef)}); err != nil {
			t.Fatalf("Reconcile() = %v", err)
		}
	}
	check := func(when string, want float64) {
		t.Helper()
		got := expireTimes(t, sDef.Namespace)
		if len(got) != 1 || got["creds"] != want {
			t.Errorf("%s: expire time = %v, want creds: %v", when, got, want)
		}
	}

	reconcile()
	check("existing secret", float64(expiresOn))

	// One minute left: the lease is renewed for another hour.
	if err := c.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		t.Fatal(err)
	}
	secret.Annotations[expiresOnLabel] = strconv.FormatInt(time.Now().Unix()+60, 10)
	if err := c.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}
	reconcile()
	reconcile()
	if err := c.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		t.Fatal(err)
	}
	renewed, err := strconv.ParseInt(secret.Annotations[expiresOnLabel], 10, 64)
	if err != nil || renewed < time.Now().Unix()+3000 {
		t.Fatalf("lease was not renewed: %s = %q", expiresOnLabel, secret.Annotations[expiresOnLabel])
	}
	check("renewed lease", float64(renewed))

	if err := c.Get(ctx, client.ObjectKeyFromObject(sDef), sDef); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, sDef); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if got := expireTimes(t, sDef.Namespace); len(got) != 0 {
		t.Errorf("deleted DbSecret: expire time = %v, want no series", got)
	}
}
