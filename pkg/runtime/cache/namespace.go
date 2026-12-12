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

package cache

import (
	"fmt"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	informersv1 "k8s.io/client-go/informers/core/v1"
	kubernetes "k8s.io/client-go/kubernetes"
	k8scache "k8s.io/client-go/tools/cache"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
)

// NamespaceCache is responsible of keeping track of namespaces
// annotations, and caching those related to the ACK controller.
type NamespaceCache struct {
	sync.RWMutex
	log logr.Logger
	// namespaceInfos maps namespaces names to their known namespaceInfo
	namespaceInfos map[string]*namespaceInfo
	// watchScope is the list of namespaces we are watching
	watchScope []string
	// ignored is the list of namespaces we are ignoring
	ignored []string
	// hasSynced is a function that will return true once the namespace
	// informer has received "at least" once the full list of the namespaces,
	// and the event handler has stored them in namespaceInfos.
	hasSynced func() bool
}

// NewNamespaceCache instanciate a new NamespaceCache.
func NewNamespaceCache(log logr.Logger, watchScope []string, ignored []string) *NamespaceCache {
	return &NamespaceCache{
		log:            log.WithName("cache.namespace"),
		namespaceInfos: make(map[string]*namespaceInfo),
		ignored:        ignored,
		watchScope:     watchScope,
	}
}

// Run instantiate a new shared informer for namespaces and runs it to begin processing items.
func (c *NamespaceCache) Run(clientSet kubernetes.Interface, stopCh <-chan struct{}) {
	c.log.V(1).Info("Starting namespace cache", "watchScope", c.watchScope, "ignored", c.ignored)
	informer := informersv1.NewNamespaceInformer(
		clientSet,
		informerResyncPeriod,
		k8scache.Indexers{
			k8scache.NamespaceIndex: k8scache.MetaNamespaceIndexFunc,
		},
	)
	handler, _ := informer.AddEventHandler(k8scache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			c.handleAddOrUpdate(obj, "created namespace")
		},
		UpdateFunc: func(orig, desired interface{}) {
			c.handleAddOrUpdate(desired, "updated namespace")
		},
		DeleteFunc: func(obj interface{}) {
			c.handleDelete(obj)
		},
	})
	go informer.Run(stopCh)
	// The informer has synced once it has listed the namespaces, but the
	// handler stores them asynchronously: wait for the handler.
	c.hasSynced = handler.HasSynced
}

// Missing returns true for a watched namespace that the synced cache has not
// stored yet, as when a CR arrives before the Namespace event.
func (c *NamespaceCache) Missing(namespace string) bool {
	if c == nil || !c.HasSynced() || !c.approvedNamespace(namespace) {
		return false
	}
	_, ok := c.getNamespaceInfo(namespace)
	return !ok
}

// HasSynced returns true once the namespace informer has listed the
// namespaces at least once, and the cache has stored them.
func (c *NamespaceCache) HasSynced() bool {
	return c.hasSynced != nil && c.hasSynced()
}

// GetDefaultRegion returns the default region if it it exists
func (c *NamespaceCache) GetDefaultRegion(namespace string) (string, bool) {
	info, ok := c.getNamespaceInfo(namespace)
	if ok {
		r := info.getDefaultRegion()
		return r, r != ""
	}
	return "", false
}

// GetOwnerAccountID returns the owner account ID if it exists
func (c *NamespaceCache) GetOwnerAccountID(namespace string) (string, bool) {
	info, ok := c.getNamespaceInfo(namespace)
	if ok {
		a := info.getOwnerAccountID()
		return a, a != ""
	}
	return "", false
}

// GetTeamID returns the team-id if it exists
func (c *NamespaceCache) GetTeamID(namespace string) (string, bool) {
	info, ok := c.getNamespaceInfo(namespace)
	if ok {
		a := info.getTeamID()
		return a, a != ""
	}
	return "", false
}

// GetEndpointURL returns the endpoint URL if it exists
func (c *NamespaceCache) GetEndpointURL(namespace string) (string, bool) {
	info, ok := c.getNamespaceInfo(namespace)
	if ok {
		e := info.getEndpointURL()
		return e, e != ""
	}
	return "", false
}

// GetDeletionPolicy returns the deletion policy if it exists
func (c *NamespaceCache) GetDeletionPolicy(namespace string, service string) (string, bool) {
	info, ok := c.getNamespaceInfo(namespace)
	if ok {
		e := info.getDeletionPolicy(service)
		return e, e != ""
	}
	return "", false
}

// GetDeletionPolicy returns the deletion policy if it exists
func (c *NamespaceCache) GetLabels(namespace string) map[string]string {
	info, ok := c.getNamespaceInfo(namespace)
	if ok {
		return info.labels
	}
	return nil

}

// isIgnoredNamespace returns true if the namespace is ignored
func (c *NamespaceCache) isIgnoredNamespace(namespace string) bool {
	for _, ns := range c.ignored {
		if namespace == ns {
			return true
		}
	}
	return false
}

// inWatchScope returns true if the namespace is in the watch scope
func (c *NamespaceCache) inWatchScope(namespace string) bool {
	if len(c.watchScope) == 0 {
		return true
	}
	for _, ns := range c.watchScope {
		if namespace == ns {
			return true
		}
	}
	return false
}

// approvedNamespace returns true if the namespace is not ignored and is in the watch scope
func (c *NamespaceCache) approvedNamespace(namespace string) bool {
	return !c.isIgnoredNamespace(namespace) && c.inWatchScope(namespace)
}

// namespace returns obj if it is a Namespace, and logs it otherwise.
func (c *NamespaceCache) namespace(obj interface{}) (*corev1.Namespace, bool) {
	ns, ok := obj.(*corev1.Namespace)
	if !ok {
		c.log.Info("ignoring event for an object that is not a Namespace", "type", fmt.Sprintf("%T", obj))
	}
	return ns, ok
}

func (c *NamespaceCache) handleAddOrUpdate(obj interface{}, msg string) {
	ns, ok := c.namespace(obj)
	if ok && c.approvedNamespace(ns.ObjectMeta.Name) {
		c.setNamespaceInfoFromK8sObject(ns)
		c.log.V(1).Info(msg, "name", ns.ObjectMeta.Name)
	}
}

func (c *NamespaceCache) handleDelete(obj interface{}) {
	ns, ok := c.namespace(unwrapTombstone(obj))
	if ok && c.approvedNamespace(ns.ObjectMeta.Name) {
		c.deleteNamespaceInfo(ns.ObjectMeta.Name)
		c.log.V(1).Info("deleted namespace", "name", ns.ObjectMeta.Name)
	}
}

// getNamespaceInfo reads a namespace cached annotations and
// return a given namespace default aws region, owner account id and endpoint url.
// This function is thread safe.
func (c *NamespaceCache) getNamespaceInfo(ns string) (*namespaceInfo, bool) {
	c.RLock()
	defer c.RUnlock()
	namespaceInfo, ok := c.namespaceInfos[ns]
	return namespaceInfo, ok
}

// setNamespaceInfoFromK8sObject takes a corev1.Namespace object and sets the
// namespace ACK related annotations in the cache map
func (c *NamespaceCache) setNamespaceInfoFromK8sObject(ns *corev1.Namespace) {
	nsa := ns.ObjectMeta.Annotations
	nsInfo := &namespaceInfo{}
	DefaultRegion, ok := nsa[ackv1alpha1.AnnotationDefaultRegion]
	if ok {
		nsInfo.defaultRegion = DefaultRegion
	}
	OwnerAccountID, ok := nsa[ackv1alpha1.AnnotationOwnerAccountID]
	if ok {
		nsInfo.ownerAccountID = OwnerAccountID
	}
	TeamID, ok := nsa[ackv1alpha1.AnnotationTeamID]
	if ok {
		nsInfo.teamID = TeamID
	}
	EndpointURL, ok := nsa[ackv1alpha1.AnnotationEndpointURL]
	if ok {
		nsInfo.endpointURL = EndpointURL
	}

	nsInfo.deletionPolicies = map[string]string{}
	nsDeletionPolicySuffix := "." + ackv1alpha1.AnnotationDeletionPolicy
	for key, elem := range nsa {
		if !strings.HasSuffix(key, nsDeletionPolicySuffix) {
			continue
		}
		service := strings.TrimSuffix(key, nsDeletionPolicySuffix)
		nsInfo.deletionPolicies[service] = elem
	}

	nsInfo.labels = ns.GetLabels()

	c.Lock()
	defer c.Unlock()
	c.namespaceInfos[ns.ObjectMeta.Name] = nsInfo
}

// deleteNamespace deletes an entry from cache map
func (c *NamespaceCache) deleteNamespaceInfo(ns string) {
	c.Lock()
	defer c.Unlock()
	delete(c.namespaceInfos, ns)
}

// namespaceInfo contains annotations ACK controllers care about
type namespaceInfo struct {
	// services.k8s.aws/default-region Annotation
	defaultRegion string
	// services.k8s.aws/owner-account-id Annotation
	ownerAccountID string
	// services.k8s.aws/team-id Annotation
	teamID string
	// services.k8s.aws/endpoint-url Annotation
	endpointURL string
	// {service}.services.k8s.aws/deletion-policy Annotations (keyed by service)
	deletionPolicies map[string]string

	labels map[string]string
}

// getDefaultRegion returns the default region value
func (n *namespaceInfo) getDefaultRegion() string {
	if n == nil {
		return ""
	}
	return n.defaultRegion
}

// getOwnerAccountID returns the namespace owner Account ID
func (n *namespaceInfo) getOwnerAccountID() string {
	if n == nil {
		return ""
	}
	return n.ownerAccountID
}

// getTeamID returns the namespace team-id
func (n *namespaceInfo) getTeamID() string {
	if n == nil {
		return ""
	}
	return n.teamID
}

// getEndpointURL returns the namespace Endpoint URL
func (n *namespaceInfo) getEndpointURL() string {
	if n == nil {
		return ""
	}
	return n.endpointURL
}

// getDeletionPolicy returns the namespace deletion policy for a given service
func (n *namespaceInfo) getDeletionPolicy(service string) string {
	if n == nil {
		return ""
	}
	if val, exists := n.deletionPolicies[strings.ToLower(service)]; exists {
		return val
	}
	return ""
}
