/*
Copyright 2023 Digitalis.IO.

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
	"bytes"
	"context"
	b64 "encoding/base64"
	"fmt"
	"math"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/go-logr/logr"
	"github.com/helmfile/vals"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	secretv1 "digitalis.io/vals-operator/apis/digitalis.io/v1"
	valsDb "digitalis.io/vals-operator/db"
	dbType "digitalis.io/vals-operator/db/types"
	dmetrics "digitalis.io/vals-operator/metrics"
	"digitalis.io/vals-operator/utils"
)

// ValsSecretReconciler reconciles a ValsSecret object
type ValsSecretReconciler struct {
	client.Client
	Log                      logr.Logger
	Ctx                      context.Context
	APIReader                client.Reader
	ReconciliationPeriod     time.Duration
	ExcludeNamespaces        map[string]bool
	RecordChanges            bool
	Recorder                 record.EventRecorder
	DefaultTTL               time.Duration
	DisableNamespaceSync     bool
	AllowedNamespacesForSync map[string]bool // empty = all namespaces allowed
	// BackendAuthorizer restricts which backend paths a ValsSecret in a given
	// namespace may read, across every backend. Shared with DbSecretReconciler so
	// one allowlist governs both resources. A nil or unconfigured authorizer
	// permits everything.
	BackendAuthorizer *BackendAuthorizer
	// RefPolicy validates the shape of every reference before it is authorized
	// or evaluated. A nil policy rejects every opt-in provider.
	RefPolicy *RefPolicy
	// TargetPolicy gates and allow-lists spec.target. Nil disables the feature.
	TargetPolicy *TargetPolicy

	errorCounts map[string]int
	errMu       sync.Mutex

	// unrecordedRefresh holds, per ValsSecret, a refresh request handled but
	// dropped from the status by a CRD without status.lastHandledRefreshAt.
	unrecordedRefresh map[string]string
	refreshMu         sync.Mutex
}

//+kubebuilder:rbac:groups=digitalis.io,resources=valssecrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=digitalis.io,resources=valssecrets/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=digitalis.io,resources=valssecrets/finalizers,verbs=update

// SetupWithManager sets up the controller with the Manager.
func (r *ValsSecretReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Recorder = mgr.GetEventRecorderFor("Secrets")
	pred := predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, refreshRequestedPredicate())

	return ctrl.NewControllerManagedBy(mgr).
		For(&secretv1.ValsSecret{}).
		Owns(&corev1.Secret{}).WithEventFilter(pred).
		Complete(r)
}

// refreshRequestedPredicate passes an update that changes the refresh-requested-at
// annotation. An annotation does not bump the generation, so without it the
// request would wait for the next periodic requeue.
func refreshRequestedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			return e.ObjectOld.GetAnnotations()[refreshRequestedAtAnnotation] !=
				e.ObjectNew.GetAnnotations()[refreshRequestedAtAnnotation]
		},
	}
}

// refreshPending reports whether the refresh-requested-at annotation holds a
// request that has not been handled yet.
func (r *ValsSecretReconciler) refreshPending(sDef *secretv1.ValsSecret) bool {
	requested := sDef.GetAnnotations()[refreshRequestedAtAnnotation]
	if requested == "" || requested == sDef.Status.LastHandledRefreshAt {
		return false
	}
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	return r.unrecordedRefresh[refreshKey(sDef)] != requested
}

func refreshKey(sDef *secretv1.ValsSecret) string {
	return sDef.Namespace + "/" + sDef.Name
}

// checkRefreshRecorded inspects the status returned by the API server after
// the refresh request requested was recorded. A CRD older than
// status.lastHandledRefreshAt prunes the field without an error, and the request
// would stay pending and read the backend on every reconcile. The handled value
// is kept in memory instead, so each request reads the backend once per
// operator process until the CRD is updated.
func (r *ValsSecretReconciler) checkRefreshRecorded(sDef *secretv1.ValsSecret, requested string) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	key := refreshKey(sDef)
	if sDef.Status.LastHandledRefreshAt == requested {
		delete(r.unrecordedRefresh, key)
		return
	}
	r.Log.Error(nil, "The API server dropped status.lastHandledRefreshAt: apply the updated ValsSecret CRD. "+
		"Until then a refresh request is remembered only until the operator restarts",
		"name", sDef.Name, "namespace", sDef.Namespace)
	if r.unrecordedRefresh == nil {
		r.unrecordedRefresh = map[string]string{}
	}
	r.unrecordedRefresh[key] = requested
}

func (r *ValsSecretReconciler) forgetRefresh(sDef *secretv1.ValsSecret) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	delete(r.unrecordedRefresh, refreshKey(sDef))
}

// Reconcile is the main function
func (r *ValsSecretReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var secret secretv1.ValsSecret

	err := r.Get(ctx, req.NamespacedName, &secret)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if r.shouldExclude(secret.Namespace) {
		r.Log.Info("Namespace requested is in the exclusion list, ignoring", "excluded_namespaces", r.ExcludeNamespaces)
		return ctrl.Result{}, nil
	}
	//! [finalizer]
	valsSecretFinalizerName := "vals.digitalis.io/finalizer"
	if secret.ObjectMeta.DeletionTimestamp.IsZero() {
		if !utils.ContainsString(secret.GetFinalizers(), valsSecretFinalizerName) {
			secret.SetFinalizers(append(secret.GetFinalizers(), valsSecretFinalizerName))
			if err := r.Update(context.Background(), &secret); err != nil {
				return ctrl.Result{}, err
			}
		}
	} else {
		// The object is being deleted
		r.clearErrorCount(&secret)
		r.forgetRefresh(&secret)
		if utils.ContainsString(secret.GetFinalizers(), valsSecretFinalizerName) {
			// our finalizer is present, so lets handle any external dependency
			var err error
			if secret.Spec.Target != nil {
				err = r.releaseTarget(ctx, &secret)
			} else {
				err = r.deleteSecret(ctx, &secret)
			}
			if err != nil {
				r.Log.Error(err, "Error deleting from Vals-Secret")
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}

			// remove our finalizer from the list and update it.
			secret.SetFinalizers(utils.RemoveString(secret.GetFinalizers(), valsSecretFinalizerName))
			if err := r.Update(context.Background(), &secret); err != nil {
				return ctrl.Result{}, err
			}
		}

		// Stop reconciliation as the item is being deleted
		r.Log.Info(fmt.Sprintf("Secret %s/%s deleted", secret.Namespace, secret.Name))
		dmetrics.SecretInfo.WithLabelValues(secret.Name, secret.Namespace).Set(0)
		return ctrl.Result{}, nil
	}
	//! [finalizer]

	var secretName string
	if secret.Spec.Name != "" {
		secretName = secret.Spec.Name
	} else {
		secretName = secret.Name
	}
	if secret.Spec.Target != nil {
		// Custom target: the Secret path is not used. Skip the backend read
		// entirely while the last apply is within TTL and the spec is unchanged.
		if !r.targetExpired(&secret) {
			return ctrl.Result{RequeueAfter: r.ReconciliationPeriod}, nil
		}
		// Fail fast before touching any backend when the target is not allowed.
		if _, err := r.resolveTarget(secret.Spec.Target); err != nil {
			_ = r.reconcileTarget(ctx, &secret, nil, err)
			return ctrl.Result{RequeueAfter: r.ReconciliationPeriod}, nil
		}
	} else {
		currentSecret, err := r.getSecret(secretName, secret.GetNamespace())
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}

		if currentSecret != nil && currentSecret.Name != "" && !r.hasSecretExpired(secret, currentSecret) {
			return ctrl.Result{RequeueAfter: r.ReconciliationPeriod}, nil
		}
	}

	/* Authorise every reference before touching any backend, so a denied
	   reference results in no read at all. Restricting a DbSecret's mount and role
	   is worthless on its own: the same dynamic credentials are reachable through a
	   plain `ref+vault://<mount>/creds/<role>` here. The shape check runs first and
	   always: the allowlist only sees the first reference in a string, while vals
	   expands all of them. */
	refs := make(map[string]string, len(secret.Spec.Data))
	for k, v := range secret.Spec.Data {
		ref := normalizeRef(v.Ref)
		err := r.RefPolicy.Validate(ref)
		if err == nil {
			err = r.BackendAuthorizer.Authorize(secret.Namespace, ref)
		}
		if err != nil {
			dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()
			r.Log.Error(err, "Refusing to read backend reference",
				"name", secret.Name, "namespace", secret.Namespace, "key", k)
			if r.recordingEnabled(&secret) {
				r.Recorder.Event(&secret, corev1.EventTypeWarning, "Denied", err.Error())
			}
			return ctrl.Result{}, nil
		}
		refs[k] = ref
	}

	/* Values read from a Kubernetes Secret are data, not references. They are
	   kept out of vals.Eval so that a Secret holding `ref+file://...` is not
	   expanded with the operator's privileges. */
	secretYaml := make(map[string]interface{})
	k8sValues := make(map[string]interface{})
	for k, ref := range refs {
		if strings.HasPrefix(ref, k8sSecretPrefix) {
			k8sValues[k], err = r.getKeyFromK8sSecret(ref, secret.Namespace)
			if err != nil {
				if r.recordingEnabled(&secret) {
					msg := fmt.Sprintf("Failed to get key from existing k8s secret %v", err)
					r.Recorder.Event(&secret, corev1.EventTypeNormal, "Failed", msg)
				}
				return r.errorBackoff(&secret)
			}
		} else {
			secretYaml[k] = ref
		}
	}

	start := time.Now() // Get the current time
	valsRendered, err := vals.Eval(secretYaml, vals.Options{})
	elapsedPull := time.Since(start).Milliseconds() // Calculate the elapsed time
	if err != nil {
		dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()
		r.Log.Error(err, "Failed to get secrets from secrets store", "name", secret.Name)
		if r.recordingEnabled(&secret) {
			msg := fmt.Sprintf("Failed to get secrets from secrets store %v", err)
			r.Recorder.Event(&secret, corev1.EventTypeNormal, "Failed", msg)
		}

		return r.errorBackoff(&secret)
	}
	dmetrics.SecretRetrieveTime.WithLabelValues(secret.GetName(), secret.GetNamespace()).Set(float64(elapsedPull))
	if valsRendered == nil {
		valsRendered = make(map[string]interface{}, len(k8sValues))
	}
	for k, v := range k8sValues {
		valsRendered[k] = v
	}

	data := make(map[string][]byte)
	dataStr := make(map[string]string)
	for k, v := range valsRendered {
		if secret.Spec.Data[k].Encoding == "base64" && !strings.HasPrefix(refs[k], k8sSecretPrefix) {
			sDec, err := b64.StdEncoding.DecodeString(v.(string))
			if err != nil {
				dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()
				r.Log.Error(err, "Cannot b64 decode secret. Please check encoding configuration. Requeuing.", "name", secret.Name, "namespace", secret.Namespace)
				if r.recordingEnabled(&secret) {
					r.Recorder.Event(&secret, corev1.EventTypeNormal, "Failed", "Base64 decoding failed")
				}

				return r.errorBackoff(&secret)
			}
			data[k] = sDec
			dataStr[k] = string(sDec)
		} else {
			data[k] = []byte(v.(string))
			dataStr[k] = v.(string)
		}
	}

	if secret.Spec.Target != nil {
		if err := r.reconcileTarget(ctx, &secret, dataStr, nil); err != nil {
			return r.errorBackoff(&secret)
		}
		r.clearErrorCount(&secret)
		return ctrl.Result{RequeueAfter: r.ReconciliationPeriod}, nil
	}

	/* Render any template given */
	for k, v := range secret.Spec.Template {
		b := bytes.NewBuffer(nil)
		t, err := template.New(k).Funcs(utils.SafeTemplateFuncMap()).Parse(v)
		if err != nil {
			dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()
			r.Log.Error(err, "Cannot parse template", "name", secret.Name, "namespace", secret.Namespace)
			if r.recordingEnabled(&secret) {
				msg := fmt.Sprintf("Template could not be parsed: %v", err)
				r.Recorder.Event(&secret, corev1.EventTypeNormal, "Failed", msg)
			}
			continue
		}
		if err := t.Execute(b, &dataStr); err != nil {
			dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()
			r.Log.Error(err, "Cannot render template", "name", secret.Name, "namespace", secret.Namespace)
			if r.recordingEnabled(&secret) {
				msg := fmt.Sprintf("Template could not be rendered: %v", err)
				r.Recorder.Event(&secret, corev1.EventTypeNormal, "Failed", msg)
			}
			continue
		}

		data[k] = b.Bytes()
	}

	updated, err := r.upsertSecret(&secret, data)
	if err != nil {
		dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()
		r.Log.Error(err, "Failed to create secret", "name", secret.Name, "namespace", secret.Namespace)
		return r.errorBackoff(&secret)
	}

	elapsedProcess := time.Since(start).Milliseconds() // Calculate the elapsed time
	dmetrics.SecretCreationTime.WithLabelValues(secret.GetName(), secret.GetNamespace()).Set(float64(elapsedProcess))
	dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).Set(0)

	/* Patching resources to force a rollout if required */
	if updated {
		for target := range secret.Spec.Rollout {
			if secret.Spec.Rollout[target].Name != "" && secret.Spec.Rollout[target].Kind != "" {
				if err := r.rollout(&secret, secret.Spec.Rollout[target]); err != nil {
					r.Log.Error(err, "Could not perform rollout",
						"name", secret.Name,
						"namespace", secret.Namespace,
						"kind", secret.Spec.Rollout[target].Kind,
						"name", secret.Spec.Rollout[target].Name)
				}
			}
		}
	}
	if err := r.recordApplied(ctx, &secret); err != nil {
		return r.errorBackoff(&secret)
	}
	r.clearErrorCount(&secret)
	return ctrl.Result{RequeueAfter: r.ReconciliationPeriod}, nil
}

// recordApplied stores the generation just applied to the Secret and the
// refresh request just handled, so that hasSecretExpired applies the next spec
// change or refresh request without waiting for the TTL.
func (r *ValsSecretReconciler) recordApplied(ctx context.Context, sDef *secretv1.ValsSecret) error {
	pending := r.refreshPending(sDef)
	if sDef.Status.SecretGeneration == sDef.Generation && !pending {
		return nil
	}
	// The value this reconcile read for. A newer request written meanwhile
	// differs from it and is handled on the next reconcile.
	requested := sDef.GetAnnotations()[refreshRequestedAtAnnotation]
	// A merge patch carries no resourceVersion, so a stale cached copy cannot
	// fail it with a conflict.
	orig := sDef.DeepCopy()
	sDef.Status.SecretGeneration = sDef.Generation
	if pending {
		sDef.Status.LastHandledRefreshAt = requested
	}
	if err := r.Status().Patch(ctx, sDef, client.MergeFrom(orig)); err != nil {
		r.Log.Error(err, "Cannot record the applied generation", "name", sDef.Name, "namespace", sDef.Namespace)
		return err
	}
	if pending {
		r.checkRefreshRecorded(sDef, requested)
	}
	return nil
}

// targetExpired reports whether a custom target must be re-evaluated: no
// successful apply yet, the ValsSecret generation changed since, a refresh is
// requested, the deprecated force annotation is set, or the TTL elapsed.
func (r *ValsSecretReconciler) targetExpired(sDef *secretv1.ValsSecret) bool {
	st := sDef.Status.Target
	if st == nil || st.LastApplied.IsZero() {
		return true
	}
	ready := meta.FindStatusCondition(sDef.Status.Conditions, secretv1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration != sDef.Generation {
		return true
	}
	if r.refreshPending(sDef) {
		return true
	}
	if sDef.GetAnnotations()[forceCreateAnnotation] == "true" {
		r.Log.Info("The force annotation is deprecated and reads the backend on every reconcile; set "+
			refreshRequestedAtAnnotation+" instead",
			"name", sDef.Name, "namespace", sDef.Namespace)
		return true
	}
	ttl := time.Duration(sDef.Spec.TTL) * time.Second
	if sDef.Spec.TTL <= 0 {
		ttl = r.DefaultTTL
	}
	return time.Since(st.LastApplied.Time) >= ttl
}

func (r *ValsSecretReconciler) getSecret(secretName string, namespace string) (*corev1.Secret, error) {
	var secret corev1.Secret

	err := r.Get(r.Ctx, client.ObjectKey{
		Namespace: namespace,
		Name:      secretName,
	}, &secret)
	if err != nil {
		return nil, err
	}

	return &secret, nil
}

// shouldExclude will return true if the secretDefinition is in an excluded namespace
func (r *ValsSecretReconciler) shouldExclude(sDefNamespace string) bool {
	if len(r.ExcludeNamespaces) > 0 {
		return r.ExcludeNamespaces[sDefNamespace]
	}
	return false
}

// upsertSecret will create or update a secret. Returns boolean is update or error
func (r *ValsSecretReconciler) upsertSecret(sDef *secretv1.ValsSecret, data map[string][]byte) (bool, error) {
	var secretName string
	if sDef.Spec.Name != "" {
		secretName = sDef.Spec.Name
	} else {
		secretName = sDef.Name
	}
	secret, err := r.getSecret(secretName, sDef.GetNamespace())
	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			return false, err
		}
		// secret not found, create a new empty one
		secret = &corev1.Secret{}
	}

	// Do nothing if the secret does not need updating
	if !r.secretNeedsUpdate(sDef, secret, data) {
		return false, nil
	}

	if sDef.Spec.Name != "" {
		secret.Name = sDef.Spec.Name
	} else {
		secret.Name = sDef.Name
	}
	secret.Namespace = sDef.Namespace
	secret.Data = data
	secret.Type = corev1.SecretType(sDef.Spec.Type)
	if secret.ObjectMeta.Labels == nil {
		secret.ObjectMeta.Labels = make(map[string]string)
	}
	if secret.ObjectMeta.Annotations == nil {
		secret.ObjectMeta.Annotations = make(map[string]string)
	}
	// Replace all labels and annotations on the secret
	utils.MergeMap(secret.ObjectMeta.Labels, sDef.ObjectMeta.Labels)
	secret.ObjectMeta.Labels[managedByLabel] = "vals-operator"
	utils.MergeMap(secret.ObjectMeta.Annotations, sDef.ObjectMeta.Annotations)
	secret.ObjectMeta.Annotations[lastUpdatedAnnotation] = time.Now().UTC().Format(timeLayout)
	delete(secret.ObjectMeta.Annotations, corev1.LastAppliedConfigAnnotation)
	// A request for the ValsSecret, not data of the Secret: copying it would
	// rewrite the Secret and run the rollouts on every request.
	delete(secret.ObjectMeta.Annotations, refreshRequestedAtAnnotation)
	secret.ResourceVersion = ""

	if err = controllerutil.SetControllerReference(sDef, secret, r.Scheme()); err != nil {
		return false, err
	}
	err = r.Create(r.Ctx, secret)
	if errors.IsAlreadyExists(err) {
		err = r.Update(r.Ctx, secret)
	}

	if err != nil {
		if r.recordingEnabled(sDef) {
			msg := fmt.Sprintf("Secret %s/%s not saved %v", secret.Namespace, secret.Name, err)
			r.Recorder.Event(sDef, corev1.EventTypeNormal, "Failed", msg)
		}
		dmetrics.SecretFailures.Inc()
		dmetrics.SecretError.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()
		return false, err
	}

	/* Prometheus */
	dmetrics.SecretInfo.WithLabelValues(secret.Name, secret.Namespace).SetToCurrentTime()

	if r.recordingEnabled(sDef) {
		r.Recorder.Event(sDef, corev1.EventTypeNormal, "Updated", "Secret created or updated")
	}
	r.Log.Info("Updated secret", "name", secretName, "namespace", secret.Namespace)

	if len(sDef.Spec.Databases) > 0 {
		r.updateDatabases(sDef, secret)
	} // end DB section

	return true, err
}

func (r *ValsSecretReconciler) updateDatabases(sDef *secretv1.ValsSecret, secret *corev1.Secret) {
	r.Log.Info("Syncing credentials to databases")
	for db := range sDef.Spec.Databases {
		if sDef.Spec.Databases[db].LoginCredentials.SecretName != "" {
			namespace := sDef.Spec.Databases[db].LoginCredentials.Namespace
			if sDef.Spec.Databases[db].LoginCredentials.Namespace == "" {
				namespace = sDef.Namespace
			}
			dbSecret, err := r.getSecret(sDef.Spec.Databases[db].LoginCredentials.SecretName, namespace)
			if err != nil {
				msg := fmt.Sprintf("Could not get secret %s", sDef.Spec.Databases[db].LoginCredentials.SecretName)
				r.Log.Error(err, msg)
				if r.recordingEnabled(sDef) {
					r.Recorder.Event(sDef, corev1.EventTypeNormal, "Failed", msg)
				}
				// don't give up just yet, there may be other databases
				continue
			}
			loginUsername := ""
			if sDef.Spec.Databases[db].LoginCredentials.UsernameKey != "" {
				loginUsername = string(dbSecret.Data[sDef.Spec.Databases[db].LoginCredentials.UsernameKey])
			}

			username := string(secret.Data[sDef.Spec.Databases[db].UsernameKey])
			password := string(secret.Data[sDef.Spec.Databases[db].PasswordKey])

			if username == "" || password == "" {
				msg := fmt.Sprintf("'%s' or '%s' keys do not point to a valid username or password",
					sDef.Spec.Databases[db].UsernameKey, sDef.Spec.Databases[db].PasswordKey)
				r.Log.Error(err, msg)
				return
			}

			dbQuery := dbType.DatabaseBackend{
				Username:      username,
				Password:      password,
				UserHost:      string(dbSecret.Data[sDef.Spec.Databases[db].UserHost]),
				LoginUsername: loginUsername,
				LoginPassword: string(dbSecret.Data[sDef.Spec.Databases[db].LoginCredentials.PasswordKey]),
				Driver:        sDef.Spec.Databases[db].Driver,
				Hosts:         sDef.Spec.Databases[db].Hosts,
				Port:          sDef.Spec.Databases[db].Port,
				Protocol:      sDef.Spec.Databases[db].Protocol,
				TLS:           sDef.Spec.Databases[db].TLS,
			}
			if err := valsDb.UpdateUserPassword(dbQuery); err != nil {
				r.Log.Error(err, "Cannot update DB password", "name", secret.Name, "namespace", secret.Namespace)
				if r.recordingEnabled(sDef) {
					r.Recorder.Event(sDef, corev1.EventTypeNormal, "Failed", "Cannot update database password")
				}
			}
		}
	}
}

// secretNeedsUpdate Checks if the secret data or definition has changed from the current secret
func (r *ValsSecretReconciler) secretNeedsUpdate(sDef *secretv1.ValsSecret, secret *corev1.Secret, newData map[string][]byte) bool {
	return secret == nil || secret.Name == "" ||
		!utils.ByteMapsMatch(secret.Data, newData) ||
		!utils.StringMapsMatch(
			secret.ObjectMeta.Annotations,
			sDef.ObjectMeta.Annotations,
			[]string{corev1.LastAppliedConfigAnnotation, lastUpdatedAnnotation, refreshRequestedAtAnnotation}) ||
		!utils.StringMapsMatch(
			secret.ObjectMeta.Labels,
			sDef.ObjectMeta.Labels,
			[]string{"app.kubernetes.io/managed-by"})
}

// recordingEnabled check if we want the event recorded
func (r *ValsSecretReconciler) recordingEnabled(sDef *secretv1.ValsSecret) bool {
	recordAnn := sDef.GetAnnotations()[recordingEnabledAnnotation]
	if recordAnn != "" && recordAnn != "true" {
		return false
	}
	return r.RecordChanges
}

// deleteSecret will delete a secret given its namespace and name
func (r *ValsSecretReconciler) deleteSecret(ctx context.Context, sDef *secretv1.ValsSecret) error {
	var name string
	if sDef.Spec.Name != "" {
		name = sDef.Spec.Name
	} else {
		name = sDef.Name
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sDef.Namespace,
			Name:      name,
		},
	}
	return client.IgnoreNotFound(r.Delete(ctx, secret))
}

// isNamespaceSyncAllowed returns nil if referencedNamespace may be accessed from
// a ValsSecret in valsSecretNamespace. Same-namespace refs are always allowed.
func (r *ValsSecretReconciler) isNamespaceSyncAllowed(valsSecretNamespace, referencedNamespace string) error {
	if referencedNamespace == valsSecretNamespace {
		return nil
	}
	if r.DisableNamespaceSync {
		return fmt.Errorf("cross-namespace ref+k8s:// is disabled: namespace %q cannot reference %q",
			valsSecretNamespace, referencedNamespace)
	}
	if len(r.AllowedNamespacesForSync) > 0 && !r.AllowedNamespacesForSync[referencedNamespace] {
		return fmt.Errorf("cross-namespace ref+k8s:// denied: namespace %q is not in the allowed list",
			referencedNamespace)
	}
	return nil
}

func (r *ValsSecretReconciler) getKeyFromK8sSecret(secretRef, valsSecretNamespace string) (string, error) {
	re := regexp.MustCompile(`ref\+k8s://(?P<namespace>\S+)/(?P<secretName>\S+)#(?P<key>\S+)`)
	matchMap := utils.FindAllGroups(re, secretRef)

	if !utils.K8sSecretFound(matchMap) {
		return "", fmt.Errorf("the ref+k8s secret '%s' did not match the regular expression for ref+k8s://namespace/secret-name#key", secretRef)
	}
	if err := r.isNamespaceSyncAllowed(valsSecretNamespace, matchMap["namespace"]); err != nil {
		return "", err
	}
	secret, err := r.getSecret(matchMap["secretName"], matchMap["namespace"])
	if err != nil {
		return "", err
	}
	return string(secret.Data[matchMap["key"]]), nil
}

// hasSecretExpired reports whether the Secret must be rewritten from the
// backend: a refresh is requested, the spec changed since the Secret was last
// applied, or the TTL elapsed.
func (r *ValsSecretReconciler) hasSecretExpired(sDef secretv1.ValsSecret, secret *corev1.Secret) bool {
	if r.refreshPending(&sDef) {
		return true
	}

	/* A zero SecretGeneration was never recorded: the ValsSecret was last applied
	   by an earlier version, or the CRD lacks the field. It keeps the TTL rule
	   until the next refresh records it, so an upgrade does not re-read every
	   backend at once. */
	if sDef.Status.SecretGeneration != 0 && sDef.Status.SecretGeneration != sDef.Generation {
		return true
	}

	/* if no TTL, apply a sensible default */
	if sDef.Spec.TTL <= 0 {
		sDef.Spec.TTL = int64(r.DefaultTTL.Seconds())
	}

	lastUpdated := secret.GetAnnotations()[lastUpdatedAnnotation]
	if lastUpdated == "" {
		return true
	}

	now := time.Now().UTC()
	s, err := time.Parse(timeLayout, lastUpdated)
	if err != nil {
		return true
	}

	if int64(now.Sub(s).Seconds()) > sDef.Spec.TTL {
		return true
	}

	return false
}

// errorBackoff Increments the error count annotation and uses it to calculate the backoff time
func (r *ValsSecretReconciler) errorBackoff(valsSecret *secretv1.ValsSecret) (ctrl.Result, error) {
	const maxBackoff = 120 * time.Second
	const minBackoff = 3 * time.Second
	const backoffFactor = 1.5
	// fraction of the backoff time to use as random jitter. This is applied + or - so a jitter of 0.1 allows the backoff time to be changed +/- 10%
	const jitterFraction = 0.1

	errCount := r.incErrorCount(valsSecret)

	// Calculate backoff time as minBackoff + (backoffFactor ^ errorCount)
	backoffTime := minBackoff + (time.Second * time.Duration(math.Round(math.Pow(backoffFactor, float64(errCount)))))
	if backoffTime < minBackoff {
		backoffTime = minBackoff
	} else if backoffTime > maxBackoff {
		backoffTime = maxBackoff
	}

	// Add jitter to backoff time (allow going past the maxBackoff with this as it will only be +/-10%)
	jitter := math.Round((rand.Float64() - 0.5) * float64(backoffTime) * (jitterFraction * 2))
	backoffTime += time.Duration(jitter)

	r.Log.Info(fmt.Sprintf("errorBackoff: %s  (jitter=%s)", backoffTime.String(), time.Duration(jitter).String()))
	err := r.Update(r.Ctx, valsSecret)
	if err != nil {
		r.Log.Error(err, "Error updating error count annotation")
	}
	return ctrl.Result{RequeueAfter: backoffTime}, nil
}

func (r *ValsSecretReconciler) incErrorCount(valsSecret *secretv1.ValsSecret) int {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	errKey := fmt.Sprintf("%s/%s", valsSecret.Namespace, valsSecret.Name)
	if r.errorCounts == nil {
		r.errorCounts = make(map[string]int)
	}
	r.errorCounts[errKey]++
	return r.errorCounts[errKey]
}

func (r *ValsSecretReconciler) clearErrorCount(valsSecret *secretv1.ValsSecret) {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	errKey := fmt.Sprintf("%s/%s", valsSecret.Namespace, valsSecret.Name)
	if len(r.errorCounts) < 1 {
		return
	}
	delete(r.errorCounts, errKey)
}

// rollout is used to restart the Deployment or StatefulSet
func (r *ValsSecretReconciler) rollout(sDef *secretv1.ValsSecret, rolloutTarget secretv1.RolloutTarget) error {
	var err error

	clientObject := types.NamespacedName{
		Namespace: sDef.Namespace,
		Name:      rolloutTarget.Name,
	}
	r.Log.Info(fmt.Sprintf("Rolling restart %s/%s in namespace %s", rolloutTarget.Kind, rolloutTarget.Name, sDef.Namespace))

	if strings.ToLower(rolloutTarget.Kind) == "deployment" {
		var object v1.Deployment
		err = r.Get(r.Ctx, clientObject, &object)
		if errors.IsNotFound(err) {
			msg := fmt.Sprintf("%s/%s in namespace %s not found", rolloutTarget.Kind, rolloutTarget.Name, sDef.Namespace)
			r.Log.Error(err, msg)
			return nil
		}
		if err != nil {
			return err
		}

		if object.Spec.Template.Annotations == nil {
			object.Spec.Template.Annotations = make(map[string]string)
		}
		object.Spec.Template.Annotations[restartedAnnotation] = time.Now().UTC().Format(timeLayout)
		err = r.Update(r.Ctx, &object)
		if err != nil {
			return err
		}
	} else if strings.ToLower(rolloutTarget.Kind) == "statefulset" {
		var object v1.StatefulSet
		err = r.Get(r.Ctx, clientObject, &object)
		if errors.IsNotFound(err) {
			r.Log.Error(err, fmt.Sprintf("%s/%s in namespace %s not found", rolloutTarget.Kind, rolloutTarget.Name, sDef.Namespace))
			return nil
		}
		if err != nil {
			return err
		}

		if object.Spec.Template.Annotations == nil {
			object.Spec.Template.Annotations = make(map[string]string)
		}
		object.Spec.Template.Annotations[restartedAnnotation] = time.Now().UTC().Format(timeLayout)
		err = r.Update(r.Ctx, &object)
		if err != nil {
			return err
		}
	} else {
		return fmt.Errorf("%s kind is not supported", rolloutTarget.Kind)
	}

	return nil
}
