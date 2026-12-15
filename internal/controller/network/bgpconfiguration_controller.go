/*
Copyright 2024.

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

// Package network implements network controllers for managing BGP configuration and related network resources
package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/api/equality"
	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	k8s_networkv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	frrk8sv1 "github.com/metallb/frr-k8s/api/v1beta1"
	networkv1 "github.com/openstack-k8s-operators/infra-operator/apis/network/v1beta1"
	condition "github.com/openstack-k8s-operators/lib-common/modules/common/condition"
	helper "github.com/openstack-k8s-operators/lib-common/modules/common/helper"
	labels "github.com/openstack-k8s-operators/lib-common/modules/common/labels"
	nad "github.com/openstack-k8s-operators/lib-common/modules/common/networkattachment"
	util "github.com/openstack-k8s-operators/lib-common/modules/common/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	bgp "github.com/openstack-k8s-operators/infra-operator/internal/bgp"
)

// DefaultAllowedNamespace is the namespace BGPConfigurations are reconciled in when
// the BGP_ALLOWED_NAMESPACES environment variable is not set. It is the namespace the
// OpenStack control plane is deployed to by default.
//
// This is the effective value in a real deployment today. infra-operator is not
// installed standalone: openstack-operator renders this operator's Deployment, and
// the environment it sets there is built in its own applyOperator, which does not
// pass BGP_ALLOWED_NAMESPACES through and exposes no way for an administrator to add
// it. Reading the variable here is what a patch to openstack-operator needs in order
// to set it, so a deployment whose control plane is not in this namespace can be
// configured without another infra-operator release. Until that lands, a control
// plane in a different namespace needs this default changed.
const DefaultAllowedNamespace = "openstack"

// BGPConfigurationReconciler reconciles a BGPConfiguration object
type BGPConfigurationReconciler struct {
	client.Client
	// APIReader reads from the API server, bypassing the informer cache. It is
	// used for reads a stale cache would turn into a wrong one-shot decision,
	// and is set in SetupWithManager when not provided at construction.
	APIReader client.Reader
	Kclient   kubernetes.Interface
	Scheme    *runtime.Scheme

	// cfg guards the fields below. They are read from the reconcile loop, which runs
	// concurrently with whoever configures the reconciler, so they are reached through
	// their accessors rather than directly.
	cfg sync.RWMutex
	// frrMigrationNamespace is the FRR namespace used from OpenShift 4.20 on.
	frrMigrationNamespace string
	// legacyMetalLBNamespace is the FRR namespace used by clusters that predate
	// OpenShift 4.20, where frr-k8s still lives in metallb-system.
	legacyMetalLBNamespace string
	// allowedNamespaces are the namespaces whose BGPConfigurations this operator
	// acts on. Reconciling a BGPConfiguration causes writes to the cluster's FRR
	// namespace with the operator's cluster-wide permissions, so the set of
	// namespaces allowed to trigger that is operator configuration, never
	// something a BGPConfiguration can influence (CVE-2026-133354).
	allowedNamespaces []string
}

// SetFRRMigrationNamespace overrides the namespace the operator treats as the
// OpenShift 4.20 and later FRR namespace.
func (r *BGPConfigurationReconciler) SetFRRMigrationNamespace(namespace string) {
	r.cfg.Lock()
	defer r.cfg.Unlock()
	r.frrMigrationNamespace = namespace
}

// SetLegacyMetalLBNamespace overrides the namespace the operator treats as the
// pre-OpenShift 4.20 FRR namespace.
func (r *BGPConfigurationReconciler) SetLegacyMetalLBNamespace(namespace string) {
	r.cfg.Lock()
	defer r.cfg.Unlock()
	r.legacyMetalLBNamespace = namespace
}

// SetAllowedNamespaces overrides the namespaces whose BGPConfigurations are
// reconciled. The list is copied, so a later change to the caller's slice does not
// reach the reconcile loop.
func (r *BGPConfigurationReconciler) SetAllowedNamespaces(namespaces []string) {
	r.cfg.Lock()
	defer r.cfg.Unlock()
	r.allowedNamespaces = slices.Clone(namespaces)
}

// GetLogger returns a logger object with a prefix of "controller.name" and additional controller context fields
func (r *BGPConfigurationReconciler) GetLogger(ctx context.Context) logr.Logger {
	return log.FromContext(ctx).WithName("Controllers").WithName("BGPConfiguration")
}

// splitNamespaceList parses a comma separated namespace list, dropping empty entries.
func splitNamespaceList(list string) []string {
	parts := strings.Split(list, ",")
	namespaces := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			namespaces = append(namespaces, v)
		}
	}
	return namespaces
}

// getFRRConfigurationNamespace returns the namespace FRRConfigurations are written to.
// It is operator configuration only - see BGPConfigurationSpec.FRRConfigurationNamespace
// for why the resource itself has no say in it.
func (r *BGPConfigurationReconciler) getFRRConfigurationNamespace(ctx context.Context) (string, error) {
	return bgp.GetFRRConfigurationNamespace(ctx, r.Client, r.getFRRMigrationNamespace(), r.getLegacyMetalLBNamespace())
}

func (r *BGPConfigurationReconciler) getFRRMigrationNamespace() string {
	r.cfg.RLock()
	defer r.cfg.RUnlock()
	if r.frrMigrationNamespace != "" {
		return r.frrMigrationNamespace
	}
	return bgp.OpenShiftFRRNamespace
}

func (r *BGPConfigurationReconciler) getLegacyMetalLBNamespace() string {
	r.cfg.RLock()
	defer r.cfg.RUnlock()
	if r.legacyMetalLBNamespace != "" {
		return r.legacyMetalLBNamespace
	}
	return bgp.LegacyMetalLBNamespace
}

// getAllowedNamespaces returns the namespaces whose BGPConfigurations are reconciled.
// The list is never empty: an unset or blank BGP_ALLOWED_NAMESPACES falls back to
// DefaultAllowedNamespace rather than to "every namespace", so a deployment that was
// never explicitly configured still refuses to act on a BGPConfiguration a tenant
// created in their own project.
func (r *BGPConfigurationReconciler) getAllowedNamespaces() []string {
	r.cfg.RLock()
	configured := slices.Clone(r.allowedNamespaces)
	r.cfg.RUnlock()

	if len(configured) > 0 {
		return configured
	}
	if allowed := splitNamespaceList(os.Getenv("BGP_ALLOWED_NAMESPACES")); len(allowed) > 0 {
		return allowed
	}
	return []string{DefaultAllowedNamespace}
}

func (r *BGPConfigurationReconciler) isAllowedNamespace(ns string) bool {
	return slices.Contains(r.getAllowedNamespaces(), ns)
}

//+kubebuilder:rbac:groups=network.openstack.org,resources=bgpconfigurations,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=network.openstack.org,resources=bgpconfigurations/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=network.openstack.org,resources=bgpconfigurations/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=pods,verbs=list;watch
//+kubebuilder:rbac:groups=core,resources=namespaces,verbs=get;list;watch
//+kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrconfigurations,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the BGPConfiguration object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.14.1/pkg/reconcile
func (r *BGPConfigurationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, _err error) {
	Log := r.GetLogger(ctx)

	// Fetch the BGPConfiguration instance
	instance := &networkv1.BGPConfiguration{}
	err := r.Get(ctx, req.NamespacedName, instance)
	if err != nil {
		if k8s_errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected.
			// For additional cleanup logic use finalizers. Return and don't requeue.
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return ctrl.Result{}, err
	}

	helper, err := helper.NewHelper(
		instance,
		r.Client,
		r.Kclient,
		r.Scheme,
		Log,
	)
	if err != nil {
		return ctrl.Result{}, err
	}

	// initialize status if Conditions is nil, but do not reset if it already
	// exists
	isNewInstance := instance.Status.Conditions == nil
	if isNewInstance {
		instance.Status.Conditions = condition.Conditions{}
	}

	// Save a copy of the condtions so that we can restore the LastTransitionTime
	// when a condition's state doesn't change.
	savedConditions := instance.Status.Conditions.DeepCopy()

	// Always patch the instance status when exiting this function so we can
	// persist any changes.
	defer func() {
		// Don't update the status, if reconciler Panics
		if r := recover(); r != nil {
			Log.Info(fmt.Sprintf("panic during reconcile %v\n", r))
			panic(r)
		}
		condition.RestoreLastTransitionTimes(
			&instance.Status.Conditions, savedConditions)
		if instance.Status.Conditions.IsUnknown(condition.ReadyCondition) {
			instance.Status.Conditions.Set(
				instance.Status.Conditions.Mirror(condition.ReadyCondition))
		}
		err := helper.PatchInstance(ctx, instance)
		if err != nil {
			_err = err
			return
		}
	}()

	// initialize status
	cl := condition.CreateList(
		condition.UnknownCondition(condition.ReadyCondition, condition.InitReason, condition.ReadyInitMessage),
		condition.UnknownCondition(condition.ServiceConfigReadyCondition, condition.InitReason, condition.ServiceConfigReadyInitMessage),
	)

	instance.Status.Conditions.Init(&cl)

	// Reconciling a BGPConfiguration makes the operator write FRRConfigurations into
	// the cluster's FRR namespace using its cluster-wide permissions, so only
	// BGPConfigurations in namespaces the deployment allows are acted on
	// (CVE-2026-133354).
	if !r.isAllowedNamespace(instance.Namespace) {
		return r.reconcileDisallowedNamespace(ctx, instance, helper)
	}

	// If we're not deleting this and the service object doesn't have our finalizer, add it.
	if instance.DeletionTimestamp.IsZero() && controllerutil.AddFinalizer(instance, helper.GetFinalizer()) || isNewInstance {
		return ctrl.Result{}, nil
	}

	// Handle service delete
	if !instance.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, instance, helper)
	}

	// Handle non-deleted clusters
	return r.reconcileNormal(ctx, instance, helper)
}

// SetupWithManager sets up the controller with the Manager.
func (r *BGPConfigurationReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	Log := r.GetLogger(ctx)
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}

	podFN := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		result := []reconcile.Request{}

		// For each Pod event get the list of all
		// BGPConfiguration to trigger reconcile for the one in the same namespace
		bgpConfigurationList := &networkv1.BGPConfigurationList{}

		listOpts := []client.ListOption{
			client.InNamespace(o.GetNamespace()),
		}
		if err := r.List(ctx, bgpConfigurationList, listOpts...); err != nil {
			Log.Error(err, "Unable to retrieve BGPConfigurationList in namespace %s", o.GetNamespace())
			return nil
		}

		// For each BGPConfiguration instance create a reconcile request
		for _, i := range bgpConfigurationList.Items {
			name := client.ObjectKey{
				Namespace: o.GetNamespace(),
				Name:      i.Name,
			}
			result = append(result, reconcile.Request{NamespacedName: name})
		}
		if len(result) > 0 {
			Log.Info("Reconcile request for:", "result", result)

			return result
		}
		return nil
	})

	frrFN := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		result := []reconcile.Request{}

		// For each FRRConfiguration event get the namespace of its openstack deployment
		// from the `bgpconfiguration.openstack.org/namespace: openstack` label,
		// get a list of all BGPConfiguration and trigger the reconcile.
		ownerNamespaceLabelSelector := labels.GetOwnerNameSpaceLabelSelector(labels.GetGroupLabel("bgpconfiguration"))
		bgpConfigurationNamespace, ok := o.GetLabels()[ownerNamespaceLabelSelector]
		if !ok {
			Log.Info(fmt.Sprintf("label %s not found for %s: %+v",
				ownerNamespaceLabelSelector, o.GetName(), o.GetLabels()))
			return nil
		}

		bgpConfigurationList := &networkv1.BGPConfigurationList{}
		listOpts := []client.ListOption{
			client.InNamespace(bgpConfigurationNamespace),
		}
		if err := r.List(ctx, bgpConfigurationList, listOpts...); err != nil {
			Log.Error(err, "Unable to retrieve BGPConfigurationList in namespace %s", bgpConfigurationNamespace)
			return nil
		}

		// For each BGPConfiguration instance create a reconcile request
		for _, i := range bgpConfigurationList.Items {
			name := client.ObjectKey{
				Namespace: bgpConfigurationNamespace,
				Name:      i.Name,
			}
			result = append(result, reconcile.Request{NamespacedName: name})
		}
		if len(result) > 0 {
			Log.Info("Reconcile request for:", "result", result)

			return result
		}
		return nil
	})

	// 'UpdateFunc', 'DeleteFunc' and 'CreateFunc' used to judge if a event about the object is
	// what we want. If that is true, the event will be processed by the reconciler.
	//
	// Both the NAD annotation and the predictableip label have to be watched: a pod
	// carrying only the label still gets an FRRConfiguration in getPodNetworkDetails,
	// so filtering the label out here would leave its routes unannounced on create and,
	// worse, still announced after the pod is gone.
	pPod := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			// Skip if
			// * no NAD annotation was configured on old object OR
			// * no NAD annotation was configured on new object AND
			// * no predictableip label was configured on old object OR
			// * no predictableip label was configured on new object AND
			// * the resourceVersion has not changed

			oldNADConfigured := true
			if val, ok := e.ObjectOld.GetAnnotations()[k8s_networkv1.NetworkAttachmentAnnot]; !ok || len(val) == 0 {
				oldNADConfigured = false
			}
			newNADConfigured := true
			if val, ok := e.ObjectNew.GetAnnotations()[k8s_networkv1.NetworkAttachmentAnnot]; !ok || len(val) == 0 {
				newNADConfigured = false
			}

			oldPredictableIPConfigured := true
			if val, ok := e.ObjectOld.GetLabels()[networkv1.PredictableIPLabel]; !ok || len(val) == 0 {
				oldPredictableIPConfigured = false
			}
			newPredictableIPConfigured := true
			if val, ok := e.ObjectNew.GetLabels()[networkv1.PredictableIPLabel]; !ok || len(val) == 0 {
				newPredictableIPConfigured = false
			}

			return (oldNADConfigured || newNADConfigured || oldPredictableIPConfigured || newPredictableIPConfigured) && e.ObjectOld.GetResourceVersion() != e.ObjectNew.GetResourceVersion()
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			// Skip if
			// * NAD annotation key is missing AND predictableip label is missing
			// * there is no additional network configured
			nadConfigured := false
			if val, ok := e.Object.GetAnnotations()[k8s_networkv1.NetworkAttachmentAnnot]; ok && len(val) > 0 {
				nadConfigured = true
			}

			predictableIPConfigured := false
			if val, ok := e.Object.GetLabels()[networkv1.PredictableIPLabel]; ok && len(val) > 0 {
				predictableIPConfigured = true
			}

			return nadConfigured || predictableIPConfigured
		},
		CreateFunc: func(e event.CreateEvent) bool {
			// Skip if
			// * NAD annotation key is missing AND predictableip label is missing
			// * there is no additional network configured
			nadConfigured := false
			if val, ok := e.Object.GetAnnotations()[k8s_networkv1.NetworkAttachmentAnnot]; ok && len(val) > 0 {
				nadConfigured = true
			}

			predictableIPConfigured := false
			if val, ok := e.Object.GetLabels()[networkv1.PredictableIPLabel]; ok && len(val) > 0 {
				predictableIPConfigured = true
			}

			return nadConfigured || predictableIPConfigured
		},
	}

	// 'UpdateFunc', 'DeleteFunc' and 'CreateFunc' used to judge if a event about the object is
	// what we want. If that is true, the event will be processed by the reconciler.
	pFRR := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			// Skip if the FRRConfiguration
			// * doesn't contain label `bgpconfiguration.openstack.org/namespace`
			ownerNamespaceLabelSelector := labels.GetOwnerNameSpaceLabelSelector(labels.GetGroupLabel("bgpconfiguration"))
			if _, ok := e.ObjectOld.GetLabels()[ownerNamespaceLabelSelector]; !ok {
				return false
			}

			return e.ObjectOld.GetResourceVersion() != e.ObjectNew.GetResourceVersion()
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			// Skip if the FRRConfiguration
			// * doesn't contain label `bgpconfiguration.openstack.org/namespace`
			ownerNamespaceLabelSelector := labels.GetOwnerNameSpaceLabelSelector(labels.GetGroupLabel("bgpconfiguration"))
			if _, ok := e.Object.GetLabels()[ownerNamespaceLabelSelector]; !ok {
				return false
			}

			return true
		},
		CreateFunc: func(e event.CreateEvent) bool {
			// Skip if the FRRConfiguration
			// * doesn't contain label `bgpconfiguration.openstack.org/namespace`
			ownerNamespaceLabelSelector := labels.GetOwnerNameSpaceLabelSelector(labels.GetGroupLabel("bgpconfiguration"))
			if _, ok := e.Object.GetLabels()[ownerNamespaceLabelSelector]; !ok {
				return false
			}

			return true
		},
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&networkv1.BGPConfiguration{}).
		// Watch pods which have additional networks configured with k8s_networkv1.NetworkAttachmentAnnot annotation or predictableip label in the same namespace
		Watches(&corev1.Pod{},
			podFN,
			builder.WithPredicates(pPod)).
		// Watch FRRConfiguration which have the `bgpconfiguration.openstack.org/namespace` label
		Watches(&frrk8sv1.FRRConfiguration{},
			frrFN,
			builder.WithPredicates(pFRR)).
		Complete(r)
}

// reconcileDisallowedNamespace handles a BGPConfiguration in a namespace the deployment
// does not allow. It reports why nothing happens, and if the resource was reconciled
// before the namespace stopped being allowed - an operator upgrade that adds the
// allowlist, or a change to it - withdraws the FRRConfigurations it created so the
// routes they advertise stop being announced, then releases the finalizer.
func (r *BGPConfigurationReconciler) reconcileDisallowedNamespace(ctx context.Context, instance *networkv1.BGPConfiguration, helper *helper.Helper) (ctrl.Result, error) {
	Log := r.GetLogger(ctx)
	allowed := r.getAllowedNamespaces()
	Log.Info("Ignoring BGPConfiguration, its namespace is not allowed",
		"namespace", instance.Namespace, "allowedNamespaces", allowed)

	instance.Status.Conditions.Set(condition.FalseCondition(
		condition.ReadyCondition,
		condition.ErrorReason,
		condition.SeverityError,
		"BGPConfiguration is ignored: namespace %s is not in the operator's allowed namespaces [%s]. "+
			"Set BGP_ALLOWED_NAMESPACES on the operator deployment to change which namespaces are allowed.",
		instance.Namespace, strings.Join(allowed, ", ")))

	// Nothing was ever created for a resource that does not carry our finalizer,
	// so there is nothing to withdraw and no reason to touch the FRR namespace.
	if !controllerutil.ContainsFinalizer(instance, helper.GetFinalizer()) {
		return ctrl.Result{}, nil
	}

	return r.releaseFRRConfigurations(ctx, instance, helper)
}

func (r *BGPConfigurationReconciler) reconcileDelete(ctx context.Context, instance *networkv1.BGPConfiguration, helper *helper.Helper) (ctrl.Result, error) {
	Log := r.GetLogger(ctx)
	Log.Info("Reconciling Service delete")

	return r.releaseFRRConfigurations(ctx, instance, helper)
}

// releaseFRRConfigurations deletes every FRRConfiguration owned by instance, wherever
// it is, and then removes the finalizer. The finalizer is kept if a deletion fails, so
// the next reconcile retries rather than orphaning configurations that would keep
// advertising their routes.
//
// The owned FRRConfigurations are discovered through the API server rather than the
// informer cache. Creating an FRRConfiguration is a direct API write, so the FRR
// informer can still be unaware of an object this operator just created when the
// instance is deleted. A cached list that misses it would release the finalizer and
// leave the object behind, and with the BGPConfiguration gone no later event retries
// the withdrawal.
func (r *BGPConfigurationReconciler) releaseFRRConfigurations(ctx context.Context, instance *networkv1.BGPConfiguration, helper *helper.Helper) (ctrl.Result, error) {
	Log := r.GetLogger(ctx)

	if err := r.deleteOwnedFRRConfigurations(ctx, instance, r.releaseReader()); err != nil {
		return ctrl.Result{}, err
	}

	// Everything this instance owns is gone, so the finalizer can be released.
	controllerutil.RemoveFinalizer(instance, helper.GetFinalizer())
	Log.Info("Released all owned FRRConfigurations successfully")

	return ctrl.Result{}, nil
}

// releaseReader returns the client the release path discovers owned
// FRRConfigurations through. It falls back to the cached client when no API reader
// is configured, as for a reconciler constructed directly instead of through
// SetupWithManager.
func (r *BGPConfigurationReconciler) releaseReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *BGPConfigurationReconciler) reconcileNormal(ctx context.Context, instance *networkv1.BGPConfiguration, helper *helper.Helper) (ctrl.Result, error) {
	Log := r.GetLogger(ctx)
	Log.Info("Reconciling Service")

	frrNamespace, err := r.getFRRConfigurationNamespace(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to determine FRR namespace: %w", err)
	}
	Log.Info("Using FRR namespace", "namespace", frrNamespace)

	// Get a list of pods which are in the same namespace as the ctlplane
	// to verify if a FRRConfiguration needs to be created for.
	podList := &corev1.PodList{}
	listOpts := []client.ListOption{
		client.InNamespace(instance.Namespace),
	}
	if err := r.List(ctx, podList, listOpts...); err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to retrieve PodList %w", err)
	}

	// get podDetail all pods which have additional interfaces configured
	podNetworkDetailList, err := getPodNetworkDetails(ctx, helper, podList)
	if err != nil {
		return ctrl.Result{}, err
	}

	// get all frrconfigs
	frrConfigList := &frrk8sv1.FRRConfigurationList{}
	listOpts = []client.ListOption{
		client.InNamespace(frrNamespace),
	}
	if err := r.List(ctx, frrConfigList, listOpts...); err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to retrieve FRRConfigurationList %w", err)
	}

	// get all frr configs for the nodes pods are scheduled on
	groupLabel := labels.GetGroupLabel("bgpconfiguration")
	frrNodeConfigs := map[string]frrk8sv1.FRRConfiguration{}
	for _, nodeName := range bgp.GetNodesRunningPods(podNetworkDetailList) {
		var nodeSelector metav1.LabelSelector

		// validate if a nodeSelector is configured for the nodeName
		// this is just for the case where metallb would change
		// the nodeSelector it puts on the FRRConfigurations it creates
		f := func(c networkv1.FRRNodeConfigurationSelectorType) bool {
			return c.NodeName == nodeName
		}
		idx := slices.IndexFunc(instance.Spec.FRRNodeConfigurationSelector, f)
		if idx >= 0 {
			nodeSelector = instance.Spec.FRRNodeConfigurationSelector[idx].NodeSelector
		} else {
			// metallb puts per default just the hostname selector in the frrconfiguration.
			// nodeSelector:
			//   matchLabels:
			//     kubernetes.io/hostname: worker-0
			nodeSelector.MatchLabels = map[string]string{
				corev1.LabelHostname: nodeName,
			}
			Log.Info(fmt.Sprintf("using default nodeSelector %+v", nodeSelector.MatchLabels))
		}

		var frrCfg *frrk8sv1.FRRConfiguration
		for _, cfg := range frrConfigList.Items {
			frrLabels := cfg.GetLabels()
			// skip checking our own managed FRRConfigurations,
			if _, ok := frrLabels[labels.GetOwnerNameLabelSelector(labels.GetGroupLabel("bgpconfiguration"))]; ok {
				continue
			}
			if equality.Semantic.DeepEqual(cfg.Spec.NodeSelector, nodeSelector) {
				frrCfg = cfg.DeepCopy()
			}
		}

		if frrCfg != nil {
			frrNodeConfigs[nodeName] = *frrCfg
		} else {
			// error, we have not found the frrConfig for the node
			return ctrl.Result{}, fmt.Errorf("no FRRConfiguration found for node %s using nodeSelector %v", nodeName, nodeSelector)
		}
	}

	// create FRRConfigurations for the podNetworkDetailList
	for _, podNetworkDetail := range podNetworkDetailList {
		err = r.createOrPatchFRRConfiguration(
			ctx,
			instance,
			&podNetworkDetail,
			frrNodeConfigs,
			labels.GetLabels(instance,
				groupLabel,
				map[string]string{
					groupLabel + "/pod-name": podNetworkDetail.Name,
				}),
			frrNamespace,
		)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	// delete our managed FRRConfigurations where there is no longer a pod in podNetworkDetailList
	// because the pod was deleted/completed/failed/unknown
	if err := r.deleteStaleFRRConfigurations(ctx, instance, podNetworkDetailList, frrConfigList, groupLabel); err != nil {
		return ctrl.Result{}, err
	}

	// Withdraw anything this instance owns outside the FRR namespace now in use: the
	// legacy metallb-system namespace on a cluster that predates OpenShift 4.20, and
	// the namespace spec.frrConfigurationNamespace named back when that field was
	// honoured.
	//
	// A failure here is returned rather than logged: the configurations left behind
	// keep advertising their routes, and nothing else would retry the withdrawal
	// until some later event reconciles this instance again.
	if err := r.deleteOwnedFRRConfigurations(ctx, instance, r.Client, frrNamespace); err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to clean up FRRConfigurations outside FRR namespace %s: %w", frrNamespace, err)
	}

	Log.Info("Reconciled Service successfully")
	return ctrl.Result{}, nil
}

// deleteStaleFRRConfigurations deletes the FRRConfigurations instance owns whose pod is
// no longer in podNetworkDetailList, because it was deleted, completed, failed or went
// unknown.
//
// frrConfigList holds every FRRConfiguration in the FRR namespace, which is shared: the
// node configurations frr-k8s is given, and the configurations every other
// BGPConfiguration on the cluster owns. Only the ones carrying this instance's owner
// name and namespace are ours to delete. Without that check, two control planes would
// each treat the other's configurations as stale and delete them in a loop - which
// the FRR namespace no longer being per-resource makes reachable.
func (r *BGPConfigurationReconciler) deleteStaleFRRConfigurations(ctx context.Context, instance *networkv1.BGPConfiguration, podNetworkDetailList []bgp.PodDetail, frrConfigList *frrk8sv1.FRRConfigurationList, groupLabel string) error {
	ownerNameLabel := labels.GetOwnerNameLabelSelector(labels.GetGroupLabel("bgpconfiguration"))
	ownerNamespaceLabel := labels.GetOwnerNameSpaceLabelSelector(labels.GetGroupLabel("bgpconfiguration"))

	for _, cfg := range frrConfigList.Items {
		frrLabels := cfg.GetLabels()
		if frrLabels[ownerNameLabel] != instance.Name || frrLabels[ownerNamespaceLabel] != instance.Namespace {
			continue
		}

		podName, ok := frrLabels[groupLabel+"/pod-name"]
		if !ok {
			continue
		}

		f := func(p bgp.PodDetail) bool {
			return p.Name == podName && p.Namespace == instance.Namespace
		}
		if slices.IndexFunc(podNetworkDetailList, f) < 0 {
			// There is no pod in the namespace corrsponding to the FRRConfiguration, delete it
			if err := r.Delete(ctx, &cfg); err != nil && !k8s_errors.IsNotFound(err) {
				return fmt.Errorf("unable to delete FRRConfiguration %w", err)
			}
			r.GetLogger(ctx).Info(fmt.Sprintf("pod with name: %s either in state deleted, completed, failed or unknown, deleted FRRConfiguration %s", podName, cfg.Name))
		}
	}
	return nil
}

// deleteOwnedFRRConfigurations deletes the FRRConfigurations instance owns in every
// namespace, apart from those in keepNamespaces.
//
// discover reads the list of owned FRRConfigurations. The release path passes an
// uncached reader, where a stale list would produce a wrong one-shot decision;
// callers that reconcile again on later events can pass the cached client.
//
// The search is by owner label rather than by a list of namespaces to look in, because
// the namespace a configuration was written to is not always one the operator would
// choose now. Earlier versions wrote to the namespace named in
// spec.frrConfigurationNamespace, which is now ignored, and that field may since have
// been edited to something else again. Anything carrying this instance's owner labels
// is this instance's to withdraw, wherever an earlier version happened to put it, and
// leaving one behind means it keeps advertising its routes.
func (r *BGPConfigurationReconciler) deleteOwnedFRRConfigurations(
	ctx context.Context,
	instance *networkv1.BGPConfiguration,
	discover client.Reader,
	keepNamespaces ...string,
) error {
	Log := r.GetLogger(ctx)

	groupLabel := labels.GetGroupLabel("bgpconfiguration")
	frrConfigList := &frrk8sv1.FRRConfigurationList{}
	err := discover.List(ctx, frrConfigList, client.MatchingLabels{
		labels.GetOwnerNameLabelSelector(groupLabel):      instance.Name,
		labels.GetOwnerNameSpaceLabelSelector(groupLabel): instance.Namespace,
	})
	if err != nil {
		return fmt.Errorf("unable to retrieve owned FRRConfigurationList: %w", err)
	}

	for i := range frrConfigList.Items {
		cfg := &frrConfigList.Items[i]
		if slices.Contains(keepNamespaces, cfg.Namespace) {
			continue
		}

		if err := r.Delete(ctx, cfg); err != nil && !k8s_errors.IsNotFound(err) {
			return fmt.Errorf("unable to delete FRRConfiguration %s/%s: %w", cfg.Namespace, cfg.Name, err)
		}
		Log.Info("Deleted owned FRRConfiguration outside the FRR namespace in use",
			"namespace", cfg.Namespace, "name", cfg.Name)
	}

	return nil
}

// getPodNetworkDetails - returns the podDetails for a list of pods in status.phase: Running
// where the pod has the multus k8s_networkv1.NetworkAttachmentAnnot annotation
// and its value is not '[]' or has a predictableip label.
//
// The predictableip label is how Octavia and Designate advertise an address that is
// not part of a network attachment, so its value cannot be cross-checked against the
// pod's network status. It is only trusted because the pod is in a namespace the
// deployment allows BGPConfigurations in, and its value is rejected unless it parses
// as an IP address, so that it cannot turn into an arbitrary FRR prefix
// (CVE-2026-133354).
func getPodNetworkDetails(
	ctx context.Context,
	h *helper.Helper,
	pods *corev1.PodList,
) ([]bgp.PodDetail, error) {
	Log := h.GetLogger()
	Log.Info("Reconciling getPodNetworkDetails")
	detailList := []bgp.PodDetail{}
	if pods != nil {
		for _, pod := range pods.Items {
			// skip pods which are in deletion to make sure its FRRConfiguration gets deleted
			if !pod.DeletionTimestamp.IsZero() {
				Log.Info(fmt.Sprintf("Skipping pod as its in deletion with DeletionTimestamp set: %s", pod.Name))
				continue
			}
			// skip pods which are not in Running phase (deleted/completed/failed/unknown)
			if pod.Status.Phase != corev1.PodRunning {
				continue
			}

			// Check for pods with predictableip label
			hasPredictableIP := false
			predictableIP := ""
			if ipValue, ok := pod.Labels[networkv1.PredictableIPLabel]; ok && ipValue != "" {
				if net.ParseIP(ipValue) != nil {
					hasPredictableIP = true
					predictableIP = ipValue
				} else {
					Log.Info("Ignoring predictableip label, its value is not an IP address",
						"pod", pod.Name, "value", ipValue)
				}
			}

			hasNetworkAttachment := false
			var netAttachString string
			if netAttach, ok := pod.Annotations[k8s_networkv1.NetworkAttachmentAnnot]; ok && netAttach != "[]" {
				hasNetworkAttachment = true
				netAttachString = netAttach
			}

			// Skip pods without network attachments or predictableip label
			if !hasNetworkAttachment && !hasPredictableIP {
				continue
			}

			// Verify the nodeName information is already present in the pod spec
			if pod.Spec.NodeName == "" {
				return detailList, fmt.Errorf("empty spec.nodeName on pod %s", pod.Name)
			}

			// Initialize pod detail and network status list
			detail := bgp.PodDetail{
				Name:      pod.Name,
				Namespace: pod.Namespace,
				Node:      pod.Spec.NodeName,
			}
			var netsStatus []k8s_networkv1.NetworkStatus

			// Handle pods with network attachments
			if hasNetworkAttachment {
				netAttach := []k8s_networkv1.NetworkSelectionElement{}
				trimmed := strings.TrimSpace(netAttachString)
				var err error

				// Try to unmarshal as NetworkSelectionElement array/object (JSON format)
				if err = json.Unmarshal([]byte(netAttachString), &netAttach); err != nil {
					// Try as quoted string
					var nadName string
					if err = json.Unmarshal([]byte(netAttachString), &nadName); err != nil {
						// Fall back to unquoted string
						nadName = trimmed
					}
					netAttach = []k8s_networkv1.NetworkSelectionElement{{Name: nadName, Namespace: pod.Namespace}}
				}

				netsStatus, err = nad.GetNetworkStatusFromAnnotation(pod.Annotations)
				if err != nil {
					return detailList, fmt.Errorf("failed to get netsStatus from pod annoation - %v: %w", pod.Annotations, err)
				}
				// Verify network status annotation reflects all requested networks
				if len(netsStatus) <= len(netAttach) {
					return detailList, fmt.Errorf("metadata.Annotations['k8s.ovn.org/pod-networks'] %s on pod %s, does not match requested networks %s",
						pod.GetAnnotations()[k8s_networkv1.NetworkStatusAnnot], pod.Name, netAttachString)
				}

				netsStatusCopy := make([]k8s_networkv1.NetworkStatus, len(netsStatus))
				copy(netsStatusCopy, netsStatus)
				// Verify there are IP information for all networks in the status
				for idx, netStat := range netsStatusCopy {
					// Remove status for the pod interface (ovn-kubernetes or eth0)
					if netStat.Name == "ovn-kubernetes" || netStat.Interface == "eth0" {
						removeIndex(netsStatus, idx)
						continue
					}

					// Get ipam configuration from NAD
					nadName := strings.TrimPrefix(netStat.Name, pod.Namespace+"/")
					netAtt, err := nad.GetNADWithName(ctx, h, nadName, pod.Namespace)
					if err != nil {
						return detailList, err
					}

					ipam, err := nad.GetJSONPathFromConfig(*netAtt, ".ipam")
					if err != nil {
						return detailList, err
					}

					// Skip NADs with no ipam configured
					if ipam == "{}" {
						Log.Info(fmt.Sprintf("removing netsStatus for NAD %s for %s, IPAM configuration is empty: %s", netAtt.Name, pod.Name, ipam))
						removeIndex(netsStatus, idx)
						continue
					}

					// Verify there is IP information for the network
					if len(netStat.IPs) == 0 {
						return detailList, fmt.Errorf("no IP information for network %s on pod %s", netStat.Name, pod.Name)
					}
				}
			}

			// Handle pods with predictableip label
			if hasPredictableIP {
				netsStatus = append(netsStatus, k8s_networkv1.NetworkStatus{
					Name:      networkv1.PredictableIPLabel,
					Interface: networkv1.PredictableIPLabel,
					IPs:       []string{predictableIP},
				})
				Log.Info(fmt.Sprintf("Added predictable IP %s for pod %s", predictableIP, pod.Name))
			}

			Log.Info(fmt.Sprintf("Pod %s final network statuses: %+v", pod.Name, netsStatus))
			detail.NetworkStatus = netsStatus
			detailList = append(detailList, detail)
		}
	}

	Log.Info("Reconciled getPodNetworkDetails successfully")
	return detailList, nil
}

func removeIndex(s []k8s_networkv1.NetworkStatus, index int) []k8s_networkv1.NetworkStatus {
	return append(s[:index], s[index+1:]...)
}

// createOrPatchFRRConfiguration -
func (r *BGPConfigurationReconciler) createOrPatchFRRConfiguration(
	ctx context.Context,
	instance *networkv1.BGPConfiguration,
	podDtl *bgp.PodDetail,
	nodeFRRCfgs map[string]frrk8sv1.FRRConfiguration,
	frrLabels map[string]string,
	frrNamespace string,
) error {
	Log := r.GetLogger(ctx)
	Log.Info("Reconciling createOrUpdateFRRConfiguration")

	podPrefixes := bgp.GetFRRPodPrefixes(podDtl.NetworkStatus)
	Log.Info(fmt.Sprintf("Generated prefixes for pod %s: %v", podDtl.Name, podPrefixes))

	nodeFRRCfg := nodeFRRCfgs[podDtl.Node]

	frrConfig := &frrk8sv1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance.Namespace + "-" + podDtl.Name,
			Namespace: frrNamespace,
		},
	}

	frrConfigSpec := &frrk8sv1.FRRConfigurationSpec{}
	var routers []frrk8sv1.Router
	for _, r := range nodeFRRCfg.Spec.BGP.Routers {
		routers = append(routers, frrk8sv1.Router{
			ASN:       r.ASN,
			Neighbors: bgp.GetFRRNeighbors(r.Neighbors, podPrefixes),
			Prefixes:  podPrefixes,
		})
	}
	frrConfigSpec.BGP.Routers = routers
	frrConfigSpec.NodeSelector = nodeFRRCfg.Spec.NodeSelector

	// create or update the FRRConfiguration
	op, err := controllerutil.CreateOrPatch(ctx, r.Client, frrConfig, func() error {
		frrConfig.Labels = util.MergeMaps(frrConfig.Labels, frrLabels)
		frrConfigSpec.DeepCopyInto(&frrConfig.Spec)

		return nil
	})
	if err != nil {
		return fmt.Errorf("error create/updating service FRRConfiguration: %w", err)
	}

	if op != controllerutil.OperationResultNone {
		Log.Info("operation:", "FRRConfiguration name", frrConfig.Name, "Operation", string(op))
	}

	Log.Info("Reconciled createOrUpdateFRRConfiguration successfully")
	return nil
}
