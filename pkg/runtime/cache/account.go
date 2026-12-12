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
	"errors"
	"fmt"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	informersv1 "k8s.io/client-go/informers/core/v1"
	kubernetes "k8s.io/client-go/kubernetes"
	k8scache "k8s.io/client-go/tools/cache"
)

var (
	// ErrCARMConfigMapNotFound is an error that is returned when the CARM
	// configmap is not found.
	ErrCARMConfigMapNotFound = errors.New("CARM configmap not found")
	// ErrKeyNotFound is an error that is returned when the account ID
	// is not found in the CARM configmap.
	ErrKeyNotFound = errors.New("key not found in CARM configmap")
	// ErrEmptyValue is an error that is returned when the role ARN is empty
	// in the CARM configmap.
	ErrEmptyValue = errors.New("role value is empty in CARM configmap")
)

const (
	// ACKRoleAccountMap is the name of the configmap map object storing
	// all the AWS Account IDs associated with their AWS Role ARNs.
	ACKRoleAccountMap = "ack-role-account-map"

	// ACKRoleTeamMap is the name of the config map object storing
	// all the AWS Team IDs associated with their AWS Role ARNs.
	ACKRoleTeamMap = "ack-role-team-map"
)

// CARMMap is responsible for caching the CARM configmap
// data. It is listening to all the events related to the CARM map and
// make the changes accordingly.
type CARMMap struct {
	sync.RWMutex
	log              logr.Logger
	data             map[string]string
	configMapCreated bool
	hasSynced        func() bool
}

// NewCARMMapCache instanciate a new CARMMap.
func NewCARMMapCache(log logr.Logger) *CARMMap {
	return &CARMMap{
		log:              log.WithName("cache.carm"),
		data:             make(map[string]string),
		configMapCreated: false,
	}
}

// Run instantiate a new SharedInformer for ConfigMaps and runs it to begin processing items.
func (c *CARMMap) Run(name string, clientSet kubernetes.Interface, stopCh <-chan struct{}) {
	c.log.V(1).Info("Starting shared informer for accounts cache", "targetConfigMap", ACKRoleAccountMap)
	informer := informersv1.NewConfigMapInformer(
		clientSet,
		ackSystemNamespace,
		informerResyncPeriod,
		k8scache.Indexers{},
	)
	informer.AddEventHandler(k8scache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			c.handleAdd(name, obj)
		},
		UpdateFunc: func(orig, desired interface{}) {
			c.handleUpdate(name, desired)
		},
		DeleteFunc: func(obj interface{}) {
			c.handleDelete(name, obj)
		},
	})
	go informer.Run(stopCh)
	c.hasSynced = informer.HasSynced
}

// GetValue queries the value
// from the cached CARM configmap. It will return an error if the
// configmap is not found, the key is not found or the value
// is empty.
//
// This function is thread safe.
func (c *CARMMap) GetValue(key string) (string, error) {
	c.RLock()
	defer c.RUnlock()

	if !c.configMapCreated {
		return "", ErrCARMConfigMapNotFound
	}
	roleARN, ok := c.data[key]
	if !ok {
		return "", ErrKeyNotFound
	}
	if roleARN == "" {
		return "", ErrEmptyValue
	}
	return roleARN, nil
}

// carmConfigMap returns obj if it is the CARM configmap called name.
func (c *CARMMap) carmConfigMap(obj interface{}, name string) (*corev1.ConfigMap, bool) {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		c.log.Info("ignoring event for an object that is not a ConfigMap", "type", fmt.Sprintf("%T", obj))
		return nil, false
	}
	return cm, cm.ObjectMeta.Name == name
}

func (c *CARMMap) handleAdd(name string, obj interface{}) {
	cm, ok := c.carmConfigMap(obj, name)
	if !ok {
		return
	}
	object := cm.DeepCopy()
	// To avoid multiple mutex locks, we are updating the cache
	// and the configmap existence flag in the same function.
	configMapCreated := true
	c.updateData(configMapCreated, object.Data)
	c.log.V(1).Info("created account config map", "name", cm.ObjectMeta.Name)
}

func (c *CARMMap) handleUpdate(name string, desired interface{}) {
	cm, ok := c.carmConfigMap(desired, name)
	if !ok {
		return
	}
	object := cm.DeepCopy()
	//TODO(a-hilaly): compare data checksum before updating the cache
	c.updateData(true, object.Data)
	c.log.V(1).Info("updated account config map", "name", cm.ObjectMeta.Name)
}

func (c *CARMMap) handleDelete(name string, obj interface{}) {
	cm, ok := c.carmConfigMap(unwrapTombstone(obj), name)
	if !ok {
		return
	}
	newMap := make(map[string]string)
	// To avoid multiple mutex locks, we are updating the cache
	// and the configmap existence flag in the same function.
	configMapCreated := false
	c.updateData(configMapCreated, newMap)
	c.log.V(1).Info("deleted account config map", "name", cm.ObjectMeta.Name)
}

// updateData updates the CARM map. This function is thread safe.
func (c *CARMMap) updateData(exist bool, data map[string]string) {
	c.Lock()
	defer c.Unlock()
	c.data = data
	c.configMapCreated = exist
}

// unwrapTombstone returns the object of a delete event, which is wrapped in a
// tombstone when the informer missed the deletion and found it on a relist.
func unwrapTombstone(obj interface{}) interface{} {
	if tombstone, ok := obj.(k8scache.DeletedFinalStateUnknown); ok {
		return tombstone.Obj
	}
	return obj
}
