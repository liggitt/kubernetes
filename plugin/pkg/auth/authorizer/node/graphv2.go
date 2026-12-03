/*
Copyright 2026 The Kubernetes Authors.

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

package node

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unique"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/component-helpers/storage/ephemeral"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	pvutil "k8s.io/kubernetes/pkg/api/v1/persistentvolume"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
)

// GraphV2 holds ref counts and a way to look up a vertex for a particular API type/namespace/name.
type GraphV2 struct {
	nodesLock sync.RWMutex
	// nodes holds node records, keyed by node name.
	// This record holds all information required to authorize a request for a given node.
	nodes map[string]*nodeRecord

	pvcsLock sync.RWMutex
	// pvcs holds PVC records, keyed by PVC namespace/name.
	// This record holds all information required to process a PV/PVC/PVC reference change.
	pvcs map[refKey]*pvcRecord
}

func NewGraphV2() *GraphV2 {
	return &GraphV2{
		nodes: map[string]*nodeRecord{},
		pvcs:  map[refKey]*pvcRecord{},
	}
}

func (g *GraphV2) getNodeRecord(nodeName string) (*nodeRecord, bool) {
	g.nodesLock.RLock()
	defer g.nodesLock.RUnlock()
	v, ok := g.nodes[nodeName]
	return v, ok
}
func (g *GraphV2) updateNodeRecord(nodeName string, f func(*nodeRecord)) {
	// fast path, read-lock only
	g.nodesLock.RLock()
	v, ok := g.nodes[nodeName]
	if ok {
		f(v)
	}
	g.nodesLock.RUnlock()
	if ok {
		return
	}

	// slow path
	g.nodesLock.Lock()
	defer g.nodesLock.Unlock()
	// double-check after taking write lock
	v, ok = g.nodes[nodeName]
	if !ok {
		// insert new
		v = &nodeRecord{items: map[refKey]*atomic.Int32{}}
		g.nodes[nodeName] = v
	}
	f(v)
}

type typeNamespaceName struct {
	objectType      vertexType
	objectNamespace string
	objectName      string
}
type refKey = unique.Handle[typeNamespaceName]
type nodeRecord struct {
	updateLock sync.Lock

	itemsLock sync.RWMutex
	items     map[refKey]*atomic.Int32
}

type pvcRecord struct {
	lock      sync.RWMutex
	nodes     []string
	pvSecrets map[string][]refKey
}

func (p *pvcRecord) empty() bool {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return len(p.nodes) == 0 && len(p.pvSecrets) == 0
}

func (g *GraphV2) UpdatePod(oldPod, pod *corev1.Pod) {
	start := time.Now()
	defer func() {
		graphActionsDuration.WithLabelValues("UpdatePod").Observe(time.Since(start).Seconds())
	}()
	oldNode, oldReferences := nodeReferencesFromPod(oldPod)
	newNode, newReferences := nodeReferencesFromPod(pod)

	if oldNode == newNode && newReferences != nil {
		diff := makeDiff(oldReferences, newReferences)
		g.applyNodeRefDiff(newNode, diff, 1)
	} else {
		g.applyNodeRefDiff(newNode, newReferences, 1)
		g.applyNodeRefDiff(oldNode, oldReferences, -1)
	}
}

func (g *GraphV2) UpdatePV(oldPV, pv *corev1.PersistentVolume) {
	start := time.Now()
	defer func() {
		graphActionsDuration.WithLabelValues("UpdatePV").Observe(time.Since(start).Seconds())
	}()
	oldPVC, oldReferences := nodeReferencesFromPV(oldPV)
	newPVC, newReferences := nodeReferencesFromPV(pv)
	g.updatePVCFromPV(pv.Name, oldPVC, newPVC, oldReferences, newReferences)
}

func (g *GraphV2) UpdateVolumeAttachment(oldAttachment, attachment *storagev1.VolumeAttachment) {
	start := time.Now()
	defer func() {
		graphActionsDuration.WithLabelValues("UpdateVolumeAttachment").Observe(time.Since(start).Seconds())
	}()
}

func (g *GraphV2) UpdateResourceSlice(oldSlice, slice *resourcev1.ResourceSlice) {
	start := time.Now()
	defer func() {
		graphActionsDuration.WithLabelValues("UpdateVolumeAttachment").Observe(time.Since(start).Seconds())
	}()
}

func (g *GraphV2) UpdatePodCertificateRequest(oldPCR, pcr *certificatesv1.PodCertificateRequest) {
	start := time.Now()
	defer func() {
		graphActionsDuration.WithLabelValues("UpdateVolumeAttachment").Observe(time.Since(start).Seconds())
	}()
}

func makeDiff(oldReferences, newReferences map[refKey]int) map[refKey]int {
	if len(oldReferences) == 0 {
		return newReferences
	}
	if len(newReferences) == 0 {
		for k := range oldReferences {
			oldReferences[k] *= -1
		}
		return oldReferences
	}
	for k, v := range oldReferences {
		if newReferences[k] == v {
			delete(newReferences, k)
		} else {
			newReferences[k] -= v
		}
	}
	return newReferences
}

func nodeReferencesFromPod(pod *corev1.Pod) (string, map[refKey]int) {
	if pod == nil || pod.Spec.NodeName == "" {
		return "", nil
	}
	retval := map[refKey]int{
		ref(podVertexType, pod.Namespace, pod.Name): 1,
	}

	// Short-circuit adding edges to other resources for mirror pods.
	// A node must never be able to create a pod that grants them permissions on other API objects.
	// The NodeRestriction admission plugin prevents creation of such pods, but short-circuiting here gives us defense in depth.
	if _, isMirrorPod := pod.Annotations[corev1.MirrorPodAnnotationKey]; isMirrorPod {
		return pod.Spec.NodeName, retval
	}

	// The pod unconditionally gets access to the pod's service account.  In the
	// future, this access could be restricted based on whether or not the pod
	// actually mounts a service account token, or has a podcertificate volume.
	if len(pod.Spec.ServiceAccountName) > 0 {
		retval[ref(serviceAccountVertexType, pod.Namespace, pod.Spec.ServiceAccountName)] = 1
	}

	// Secrets
	podutil.VisitPodSecretNames(pod, func(secret string) bool {
		retval[ref(secretVertexType, pod.Namespace, secret)] = 1
		return true
	})

	// ConfigMaps
	podutil.VisitPodConfigmapNames(pod, func(configmap string) bool {
		retval[ref(configMapVertexType, pod.Namespace, configmap)] = 1
		return true
	})

	// PVCs
	for _, v := range pod.Spec.Volumes {
		claimName := ""
		if v.PersistentVolumeClaim != nil {
			claimName = v.PersistentVolumeClaim.ClaimName
		} else if v.Ephemeral != nil {
			claimName = ephemeral.VolumeClaimName(pod, &v)
		}
		if claimName != "" {
			retval[ref(pvcVertexType, pod.Namespace, claimName)] = 1
		}
	}

	// ResourceClaims
	// Grant kubelet access to all ResourceClaims referenced by or created for
	// the pod (including extended resource claims). Claims that still need to
	// be created or intentionally were not created because they are not needed
	// are skipped by PodClaims.
	for claimName := range resourceclaim.PodClaims(pod) {
		retval[ref(resourceClaimVertexType, pod.Namespace, claimName)] = 1
	}

	return pod.Spec.NodeName, retval
}

func nodeReferencesFromPV(pv *corev1.PersistentVolume) (pvc refKey, refs map[refKey]int) {
	if pv == nil || pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.Name == "" || pv.Spec.ClaimRef.Namespace == "" {
		return refKey{}, nil
	}

	retval := map[refKey]int{
		ref(pvVertexType, "", pv.Name): 1,
	}

	pvutil.VisitPVSecretNames(pv, func(namespace, secret string, kubeletVisible bool) bool {
		// This grants access to the named secret in the same namespace as the bound PVC
		if kubeletVisible {
			retval[ref(secretVertexType, namespace, secret)] = 1
		}
		return true
	})

	return ref(pvcVertexType, pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name), retval
}

func (g *GraphV2) applyNodeRefDiff(nodeName string, diff map[refKey]int, sign int32) {
	if len(nodeName) == 0 || len(diff) == 0 {
		return
	}

	g.updateNodeRecord(nodeName, func(nodeRecord *nodeRecord) {
		added, removed := nodeRecord.updateCounts(diff, sign)
		for _, added := range added {
			if added.Value().objectType == pvcVertexType {
				g.addNodeToPVC(nodeName, added)
			}
		}
		for _, removed := range removed {
			if removed.Value().objectType == pvcVertexType {
				g.removeNodeFromPVC(nodeName, removed)
			}
		}
	})
}

func (g *GraphV2) updatePVCFromPV(pv string, oldPVC, newPVC refKey, oldReferences, newReferences map[refKey]int) {
	// getOrCreate the pvc record and lock it
	// if the pv is present in the list and the pv->references are identical, return
	// compute the old references for the pv
	// compute the new references for the pv

}
func (g *GraphV2) addNodeToPVC(node string, pvc refKey) {
	// getOrCreate the pvc record and lock it
	// if the node is already present in the pvc list, return
	// if there are pv / secret counts, add those to the node record
}
func (g *GraphV2) removeNodeFromPVC(node string, pvc refKey) {
	// get pvc record; if absent, return; if present, lock it
	// if the node is absent from the pvc list, return
	// if there are pv / secret counts, drop those from the node record
}

func (r *nodeRecord) updateCounts(references map[refKey]int, sign int32) (added, removed []refKey) {
	r.updateLock.Lock()
	defer r.updateLock.Unlock()
	for k, v := range references {
		counter, created := r.getOrCreate(k)
		if counter.Add(int32(v)*sign) <= 0 {
			r.items.delete(k)
			removed = append(removed, k)
		} else if created {
			added = append(added, k)
		}
	}
	return
}
func (r *nodeRecord) hasRef(key refKey) bool {
	value, ok := r.items.get(key)
	return ok && value.Load() > 0
}

func ref(objectType vertexType, objectNamespace, objectName string) refKey {
	return refKey(unique.Make(typeNamespaceName{objectType, objectNamespace, objectName}))
}

// relatedToObject returns true if the specified node is related to the specified type/namespace/name
func (g *GraphV2) relatedToObject(nodeName string, objectType vertexType, objectNamespace, objectName string) (bool, error) {
	nodeRecord, exists := g.nodes.get(nodeName)
	if !exists {
		return false, fmt.Errorf("unknown node '%s' cannot get %s %s/%s", nodeName, vertexTypes[objectType], objectNamespace, objectName)
	}
	if !nodeRecord.hasRef(ref(objectType, objectNamespace, objectName)) {
		return false, fmt.Errorf("node '%s' cannot get %s %s/%s, no relationship to this object was found in the node authorizer graph", nodeName, vertexTypes[objectType], objectNamespace, objectName)
	}
	return true, nil
}
