// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package runtime

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	kubernetes "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrlrt "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	ctrlrtmanager "sigs.k8s.io/controller-runtime/pkg/manager"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcfg "github.com/aws-controllers-k8s/runtime/pkg/config"
	"github.com/aws-controllers-k8s/runtime/pkg/featuregate"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	ackrtcache "github.com/aws-controllers-k8s/runtime/pkg/runtime/cache"
	"github.com/aws-controllers-k8s/runtime/pkg/runtime/iamroleselector"
	acktypes "github.com/aws-controllers-k8s/runtime/pkg/types"
	ackutil "github.com/aws-controllers-k8s/runtime/pkg/util"
)

const (
	// NamespaceKubeNodeLease is the name of the Kubernetes namespace that
	// contains the kube-node-lease resources (used for node hearthbeats)
	NamespaceKubeNodeLease = "kube-node-lease"
	// NamespacePublic is the name of the Kubernetes namespace that contains
	// the public info (ConfigMaps)
	NamespaceKubePublic = "kube-public"
	// NamespaceSystem is the name of the Kubernetes namespace where we place
	// system components.
	NamespaceKubeSystem = "kube-system"
)

// serviceController wraps a number of `controller-runtime.Reconciler` that are
// related to a specific AWS service API.
type serviceController struct {
	acktypes.ServiceControllerMetadata
	metaLock sync.RWMutex
	// rmFactories is a map of resource manager factories, keyed by the
	// GroupKind of the resource managed by the resource manager produced by
	// that factory
	rmFactories map[string]acktypes.AWSResourceManagerFactory
	// reconcilers is a map containing AWSResourceReconciler objects that are
	// bound to the `controller-runtime.Manager` in `BindControllerManager`
	reconcilers []acktypes.AWSResourceReconciler
	// fieldExportReconciler contains a reconciler that for the field export
	// process and is bound to the `controller-runtime.Manager` in
	// `BindControllerManager`
	fieldExportReconciler acktypes.Reconciler
	// resourceFieldExportReconcilers is a slice containing
	// FieldExportReconciler objects that are bound to each resource
	resourceFieldExportReconcilers []acktypes.FieldExportReconciler
	// log refers to the logr.Logger object handling logging for the service
	// controller
	log logr.Logger
	// metrics contains a collection of Prometheus metric objects that the
	// service controller and its reconcilers track
	metrics *ackmetrics.Metrics
	// cfg is stashed from BindControllerManager so that NewAWSConfig can
	// read controller-level settings (e.g. HTTPClientTimeout) without
	// changing the public ServiceController interface.
	cfg ackcfg.Config
}

// GetReconcilers returns a slice of types.AWSResourceReconcilers associated
// with this service controller
func (c *serviceController) GetReconcilers() []acktypes.AWSResourceReconciler {
	c.metaLock.RLock()
	defer c.metaLock.RUnlock()
	return c.reconcilers
}

// GetResourceManagerFactories returns the map of resource manager
// factories, keyed by the GroupKind of the resource managed by the resource
// manager produced by that factory
func (c *serviceController) GetResourceManagerFactories() map[string]acktypes.AWSResourceManagerFactory {
	c.metaLock.RLock()
	defer c.metaLock.RUnlock()
	return c.rmFactories
}

// getResourceInstalled returns whether the given resource plural has been
// installed into the cluster, and is accessible by the service controller.
func (c *serviceController) getResourceInstalled(mgr ctrlrt.Manager, resourcePlural string) (bool, error) {
	clusterConfig := mgr.GetConfig()
	clientSet, err := kubernetes.NewForConfig(clusterConfig)
	if err != nil {
		return false, err
	}

	gv := schema.GroupVersion{
		Group:   ackv1alpha1.GroupVersion.Group,
		Version: ackv1alpha1.GroupVersion.Version,
	}

	// Ensure GV is supported
	if err = discovery.ServerSupportsVersion(clientSet, gv); err != nil {
		return false, nil
	}

	httpClient, err := rest.HTTPClientFor(clusterConfig)
	if err != nil {
		return false, err
	}

	restMapperClient, err := apiutil.NewDynamicRESTMapper(clusterConfig, httpClient)
	if err != nil {
		return false, err
	}

	gvr := schema.GroupVersionResource{
		Group:    ackv1alpha1.GroupVersion.Group,
		Version:  ackv1alpha1.GroupVersion.Version,
		Resource: strings.ToLower(resourcePlural),
	}

	// Ensure individual kind is supported
	if _, err := restMapperClient.KindFor(gvr); meta.IsNoMatchError(err) {
		return false, nil
	}

	return true, nil
}

// GetFieldExportInstalled returns whether the FieldExport CRD has been
// installed into the cluster, and is accessible by the service controller.
func (c *serviceController) GetFieldExportInstalled(mgr ctrlrt.Manager) (bool, error) {
	return c.getResourceInstalled(mgr, "fieldexports")
}

// WithLogger sets up the service controller with the supplied logger
func (c *serviceController) WithLogger(log logr.Logger) acktypes.ServiceController {
	c.log = log
	return c
}

// WithPrometheusRegistry registers all ACK service controller metrics with the
// supplied prometheus Registry
func (c *serviceController) WithPrometheusRegistry(
	reg prometheus.Registerer,
) acktypes.ServiceController {
	if c.metrics == nil {
		return c
	}
	for _, collector := range c.metrics.Collectors() {
		reg.MustRegister(collector)
	}
	return c
}

// WithResourceManagerFactories sets the controller up to manage resources with
// a set of supplied factories
func (c *serviceController) WithResourceManagerFactories(
	rmfs []acktypes.AWSResourceManagerFactory,
) acktypes.ServiceController {
	c.metaLock.Lock()
	defer c.metaLock.Unlock()

	if c.rmFactories == nil {
		c.rmFactories = make(
			map[string]acktypes.AWSResourceManagerFactory,
			len(rmfs),
		)
	}

	for _, rmf := range rmfs {
		c.rmFactories[rmf.ResourceDescriptor().GroupVersionKind().GroupKind().String()] = rmf
	}
	return c
}

// BindControllerManager takes a `controller-runtime.Manager`, creates all the
// AWSResourceReconcilers needed for the service and binds all of the
// reconcilers within the service controller with that manager. The adoption
// reconciler will only be started if the types have been registered in the
// cluster.
func (c *serviceController) BindControllerManager(mgr ctrlrt.Manager, cfg ackcfg.Config) error {
	c.metaLock.Lock()
	defer c.metaLock.Unlock()
	c.cfg = cfg

	namespaces, err := cfg.GetWatchNamespaces()
	if err != nil {
		return fmt.Errorf("unable to get watch namespaces: %v", err)
	}

	carmCache := ackrtcache.New(c.log, ackrtcache.Config{
		WatchScope: namespaces,
		Ignored:    defaultIgnoredNamespaces(),
	}, cfg.FeatureGates)
	clusterConfig := mgr.GetConfig()
	clientSet, err := kubernetes.NewForConfig(clusterConfig)
	if err != nil {
		return err
	}
	// The CARM caches back cross account resource management and the CARM
	// namespace annotations (owner account, region, endpoint URL). We run
	// them only when --enable-carm is set to true and --watch-namespace is
	// set to zero or more than one namespaces, since the namespace informer
	// needs cluster-wide list/watch on namespaces. The namespace
	// deletion-policy annotation does not depend on CARM: see
	// deletionPolicyNamespaceCache.
	carmRunning := false
	if cfg.EnableCARM {
		if len(namespaces) == 1 {
			c.log.V(0).Info("--enable-carm is set to true but --watch-namespace is set to a single namespace. CARM will not be enabled.")
		} else {
			// Run the caches. This will not block as the caches are run in
			// separate goroutines.
			carmCache.Run(clientSet)
			// Wait for the caches to sync
			ctx := context.TODO()
			synced := carmCache.WaitForCachesToSync(ctx)
			c.log.Info("Waited for the caches to sync", "synced", synced)
			carmRunning = true
		}
	}

	exporterInstalled := false
	exporterLogger := c.log.WithName("exporter")

	if cfg.EnableFieldExportReconciler {
		exporterInstalled, err = c.GetFieldExportInstalled(mgr)
		if err != nil {
			exporterLogger.Error(err, "unable to determine if the FieldExport CRD is installed in the cluster")
		} else if !exporterInstalled {
			exporterLogger.Info("FieldExport CRD not installed. The field export reconciler will not be started")
		} else {
			rec := NewFieldExportReconcilerForFieldExport(c, exporterLogger, cfg, c.metrics, carmCache)
			if err := rec.BindControllerManager(mgr); err != nil {
				return err
			}
			c.fieldExportReconciler = rec
		}
	}

	// Get the list of resources to reconcile from the config
	reconcileResources, err := cfg.GetReconcileResources()
	if err != nil {
		return fmt.Errorf("error parsing reconcile resources: %v", err)
	}

	if len(reconcileResources) == 0 {
		c.log.Info("No resources? Did they all go on vacation? Defaulting to reconciling all resources.")
	}

	irsCache := iamroleselector.NewCache(c.log)
	// only run the IAMRoleSelector cache if the feature gate is enabled
	if cfg.FeatureGates.IsEnabled(featuregate.IAMRoleSelector) {
		// init dynamic client
		clusterConfig := mgr.GetConfig()
		dynamicClient, err := dynamic.NewForConfig(clusterConfig)
		if err != nil {
			return err
		}
		irsCache.Run(dynamicClient, clientSet, context.TODO().Done())
		// Wait for the cache to sync, as for CARM above. Before that, Matches
		// finds no selector, and a resource would be reconciled with the
		// controller's own role, in its account and region.
		synced := irsCache.WaitForCacheSync(context.TODO())
		c.log.Info("Waited for the IAMRoleSelector cache to sync", "synced", synced)
	}

	deletionPolicyNamespaces := c.deletionPolicyNamespaceCache(
		cfg, namespaces, carmRunning, carmCache, irsCache, clientSet,
	)

	// Filter the resource manager factories
	filteredRMFs := c.rmFactories
	if len(reconcileResources) > 0 {
		filteredRMFs = make(map[string]acktypes.AWSResourceManagerFactory)
		for key, rmf := range c.rmFactories {
			rd := rmf.ResourceDescriptor()
			resourceKind := rd.GroupVersionKind().Kind

			if ackutil.InStrings(resourceKind, reconcileResources) {
				filteredRMFs[key] = rmf
				c.log.Info("including reconciler for resource kind", "kind", resourceKind)
			} else {
				c.log.Info("excluding reconciler for resource kind", "kind", resourceKind, "reason", "not in reconcile-resources flag")
			}
		}
	}

	bind := func(rmf acktypes.AWSResourceManagerFactory) error {
		rec := newReconcilerWithClient(
			c, nil, rmf, c.log, cfg, c.metrics, carmCache, irsCache, deletionPolicyNamespaces,
		)
		if err := rec.BindControllerManager(mgr); err != nil {
			return err
		}
		c.reconcilers = append(c.reconcilers, rec)

		if cfg.EnableFieldExportReconciler && exporterInstalled {
			rd := rmf.ResourceDescriptor()
			feRec := NewFieldExportReconcilerForAWSResource(c, exporterLogger, cfg, c.metrics, carmCache, rd)
			if err := feRec.BindControllerManager(mgr); err != nil {
				return err
			}
			c.resourceFieldExportReconcilers = append(c.resourceFieldExportReconcilers, feRec)
		}
		return nil
	}

	for _, rmf := range filteredRMFs {
		if cfg.LazyBindReconcilers {
			gvk := rmf.ResourceDescriptor().GroupVersionKind()
			installed, err := crdInstalled(mgr, gvk)
			if err != nil {
				return fmt.Errorf("checking if CRD for %s is installed: %w", gvk, err)
			}
			if !installed {
				c.log.Info("CRD not installed, deferring reconciler binding", "kind", gvk.Kind)
				if err := mgr.Add(c.lazyBinder(mgr, rmf, cfg.LazyBindRetryInterval, bind)); err != nil {
					return err
				}
				continue
			}
		}
		if err := bind(rmf); err != nil {
			return err
		}
	}

	return nil
}

// crdInstalled returns whether the cluster serves the given GVK.
func crdInstalled(mgr ctrlrt.Manager, gvk schema.GroupVersionKind) (bool, error) {
	_, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if err == nil {
		return true, nil
	}
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return false, err
}

// lazyBinder returns a manager Runnable that waits for the resource's CRD to
// be installed and then binds its reconciler. A bind failure is returned to
// the manager, which shuts down gracefully and returns the error from Start.
func (c *serviceController) lazyBinder(
	mgr ctrlrt.Manager,
	rmf acktypes.AWSResourceManagerFactory,
	interval time.Duration,
	bind func(acktypes.AWSResourceManagerFactory) error,
) ctrlrtmanager.Runnable {
	gvk := rmf.ResourceDescriptor().GroupVersionKind()
	log := c.log.WithValues("kind", gvk.Kind, "group", gvk.Group)
	return ctrlrtmanager.RunnableFunc(func(ctx context.Context) error {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			installed, err := crdInstalled(mgr, gvk)
			if err != nil {
				log.Error(err, "error checking if CRD is installed, will retry")
			} else if installed {
				log.Info("CRD is now installed, binding reconciler")
				c.metaLock.Lock()
				defer c.metaLock.Unlock()
				if err := bind(rmf); err != nil {
					return fmt.Errorf("binding reconciler for %s: %w", gvk, err)
				}
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
	})
}

// namespaceAccessReviewTimeout bounds the SelfSubjectAccessReview requests made
// at startup to decide whether the namespace informer can run.
const namespaceAccessReviewTimeout = 10 * time.Second

// defaultIgnoredNamespaces returns the namespaces the namespace caches ignore.
// NOTE: Maybe we should make this configurable? It's not clear that we'd ever
// want to watch these namespaces.
func defaultIgnoredNamespaces() []string {
	return []string{
		NamespaceKubeSystem,
		NamespaceKubePublic,
		NamespaceKubeNodeLease,
	}
}

// deletionPolicyNamespaceCache returns the running namespace cache the
// reconcilers read the namespace deletion-policy annotation from:
//
//   - the CARM namespace cache, if CARM is running;
//   - the IAMRoleSelector namespace cache, if its feature gate is enabled;
//   - otherwise, unless --watch-namespace is a single namespace, a dedicated
//     namespace cache, started only if the controller may list and watch
//     namespaces cluster-wide. Startup does not wait for it to sync.
//
// It returns nil when no namespace cache can run. The reconcilers then read
// the Namespace from the API server when a resource is deleted.
//
// The CARM namespace cache is not started for this purpose, because it also
// backs the CARM namespace annotations (owner account, region, endpoint URL),
// which must stay gated on CARM.
func (c *serviceController) deletionPolicyNamespaceCache(
	cfg ackcfg.Config,
	namespaces []string,
	carmRunning bool,
	carmCache ackrtcache.Caches,
	irsCache *iamroleselector.Cache,
	clientSet kubernetes.Interface,
) *ackrtcache.NamespaceCache {
	switch {
	case carmRunning:
		return carmCache.Namespaces
	case cfg.FeatureGates.IsEnabled(featuregate.IAMRoleSelector) && irsCache != nil:
		return irsCache.Namespaces
	case len(namespaces) == 1:
		// An informer would need cluster-wide list/watch on namespaces to
		// cache a single one; reading it on delete only needs a namespaced
		// Role.
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), namespaceAccessReviewTimeout)
	defer cancel()
	allowed, err := canListAndWatchNamespaces(ctx, clientSet)
	if err != nil || !allowed {
		c.log.Info(
			"not starting the namespace cache for the namespace deletion-policy annotation; "+
				"namespaces will be read from the API server when resources are deleted",
			"reason", namespaceCacheSkipReason(err),
		)
		return nil
	}
	nsCache := ackrtcache.NewNamespaceCache(c.log, namespaces, defaultIgnoredNamespaces())
	nsCache.Run(clientSet, make(chan struct{}))
	c.log.Info("started the namespace cache for the namespace deletion-policy annotation")
	return nsCache
}

func namespaceCacheSkipReason(err error) string {
	if err != nil {
		return fmt.Sprintf("could not check list/watch access on namespaces: %v", err)
	}
	return "list/watch on namespaces is not allowed"
}

// canListAndWatchNamespaces reports whether the controller may list and watch
// namespaces cluster-wide, which a namespace informer needs.
func canListAndWatchNamespaces(ctx context.Context, clientSet kubernetes.Interface) (bool, error) {
	for _, verb := range []string{"list", "watch"} {
		review, err := clientSet.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx,
			&authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Verb:     verb,
						Resource: "namespaces",
					},
				},
			},
			metav1.CreateOptions{},
		)
		if err != nil {
			return false, err
		}
		if !review.Status.Allowed {
			return false, nil
		}
	}
	return true, nil
}

// GetMetadata returns the metadata associated with the service controller.
func (c *serviceController) GetMetadata() acktypes.ServiceControllerMetadata {
	return c.ServiceControllerMetadata
}

// NewServiceController returns a new serviceController instance
func NewServiceController(
	svcAlias string,
	svcAPIGroup string,
	versionInfo acktypes.VersionInfo,
) acktypes.ServiceController {
	return &serviceController{
		ServiceControllerMetadata: acktypes.ServiceControllerMetadata{
			VersionInfo:     versionInfo,
			ServiceAlias:    svcAlias,
			ServiceAPIGroup: svcAPIGroup,
		},
		metrics: ackmetrics.NewMetrics(svcAlias),
	}
}
