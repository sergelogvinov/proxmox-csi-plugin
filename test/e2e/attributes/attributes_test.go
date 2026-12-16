//go:build e2e

/*
Copyright 2023 The Kubernetes Authors.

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

package attributes

import (
	"maps"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	proxmoxcsi "github.com/sergelogvinov/proxmox-csi-plugin/pkg/csi"
	"github.com/sergelogvinov/proxmox-csi-plugin/test/e2e/framework"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestVolumeAttributesClassModify covers VolumeAttributesClass (docs/volume-attributes.yaml):
// a bound PVC's mutable Proxmox disk parameters can be changed after
// provisioning by pointing spec.volumeAttributesClassName at a new class,
// without recreating the volume. ControllerModifyVolume requires the volume
// to already be published (attached to a VM), so this needs a running pod -
// unlike a StorageClass, it does not need to be pre-provisioned by the
// cluster operator: it's a throwaway parameter set owned by this test, so
// the test creates and tears down the VolumeAttributesClass objects itself.
func TestVolumeAttributesClassModify(t *testing.T) {
	f := framework.New(t)
	require := require.New(t)

	const stsName = "attributes"

	// Two classes with distinct parameters (mirroring docs/volume-attributes.yaml's
	// "test"/"test-2" pair), so the test can assert an actual transition
	// between them, not just that a single class can be applied once.
	vacs := []struct {
		Name       string
		Parameters map[string]string
	}{
		{
			Name: f.Namespace + "-attrs-1",
			Parameters: map[string]string{
				"backup":   "true",
				"diskIOPS": "400",
				"diskMBps": "120",
			},
		},
		{
			Name: f.Namespace + "-attrs-2",
			Parameters: map[string]string{
				"backup":   "false",
				"diskIOPS": "500",
				"diskMBps": "200",
			},
		},
	}

	for _, vac := range vacs {
		createVolumeAttributesClass(f, vac.Name, vac.Parameters)
	}

	// Create a single-replica StatefulSet so the PVC is bound to a pod -
	// ControllerModifyVolume refuses to modify a volume that isn't
	// currently published to a VM.
	pvc0, pv0 := createStatefulSet(f, stsName)
	pvc0Name := pvc0.Name

	require.Nil(pvc0.Status.CurrentVolumeAttributesClassName, "pvc %s already has a volumeattributesclass before the test set one", pvc0Name)

	// If E2E_PROXMOX_CONFIG is set, also confirm the change actually landed
	// on the Proxmox side: find the VM behind the Kubernetes node pod-0 is
	// running on, then the SCSI disk backing this PVC's volume, and compare
	// its raw options against what the applied VolumeAttributesClass should
	// have produced - not just trust that Kubernetes reports success.
	pxPool, err := framework.NewProxmoxPool(f.Config)
	require.NoError(err, "failed to build proxmox pool from %s", f.Config.ProxmoxConfig)

	var node0 *corev1.Node

	if pxPool != nil {
		node0 = getPodNode(f, stsName+"-0")
	} else {
		f.Logf("E2E_PROXMOX_CONFIG not set, skipping direct Proxmox-side verification")
	}

	// Apply each class in turn and confirm the PVC actually converges onto
	// it, rather than getting stuck Pending/Infeasible.
	for _, vac := range vacs {
		applyVolumeAttributesClass(f, pvc0Name, vac.Name)

		if pxPool == nil {
			continue
		}

		// Translate the VolumeAttributesClass parameters through the same
		// ExtractModifyVolumeParameters/ToCFG path ControllerModifyVolume
		// itself uses, so the expected Proxmox option keys (iops_rd/iops_wr,
		// mbps_rd/mbps_wr, backup="0"/"1", ...) can't drift from what the
		// driver actually sends.
		want, err := proxmoxcsi.ExtractModifyVolumeParameters(vac.Parameters)
		require.NoError(err, "failed to translate volumeattributesclass %s parameters", vac.Name)

		f.Logf("checking vm disk options for pvc %s on the proxmox side", pvc0Name)

		ctx, cancel := f.Context()
		gotOptions, err := framework.VolumeDiskOptions(ctx, pxPool, node0, pv0)

		cancel()
		require.NoError(err, "failed to read proxmox disk options for pvc %s", pvc0Name)

		for key, wantValue := range want.ToCFG() {
			require.Equal(wantValue, gotOptions[key],
				"vm disk option %s does not match volumeattributesclass %s after modifying pvc %s", key, vac.Name, pvc0Name)
		}

		f.Logf("vm disk options for pvc %s match volumeattributesclass %s: %v", pvc0Name, vac.Name, gotOptions)
	}
}

// TestVolumeAttributesClassReattach covers what happens to a modified volume
// once it is detached and attached again: the PVC still points at its
// VolumeAttributesClass, so the reattached disk must carry that class's
// options, on top of the StorageClass options for everything the class
// doesn't set. Kubernetes doesn't report disk options, so this can only be
// asserted through the Proxmox API - skipped (t.Skip) when
// E2E_PROXMOX_CONFIG is unset.
func TestVolumeAttributesClassReattach(t *testing.T) {
	if framework.SharedConfig.ProxmoxConfig == "" {
		t.Skip("E2E_PROXMOX_CONFIG not set - disk options aren't visible from Kubernetes, so there is nothing to assert without direct Proxmox API access")
	}

	f := framework.New(t)
	require := require.New(t)

	const stsName = "reattach"

	pxPool, err := framework.NewProxmoxPool(f.Config)
	require.NoError(err, "failed to build proxmox pool from %s", f.Config.ProxmoxConfig)

	ctx, cancel := f.Context()
	sc, err := f.Client.Clientset.StorageV1().StorageClasses().Get(ctx, f.Config.StorageClass, metav1.GetOptions{})

	cancel()
	require.NoError(err, "failed to get storageclass %s", f.Config.StorageClass)

	scParams, err := proxmoxcsi.ExtractParameters(sc.Parameters)
	require.NoError(err, "failed to translate storageclass %s parameters", sc.Name)

	scOptions := scParams.ToCFG()

	// Invert the StorageClass's backup flag, so the two classes always
	// differ and a disk that fell back to the StorageClass options can't
	// pass the final check, whatever StorageClass the suite runs with.
	vacName := f.Namespace + "-attrs"
	vacParams := map[string]string{
		"backup":   strconv.FormatBool(scOptions["backup"] != "1"),
		"diskIOPS": "500",
		"diskMBps": "200",
	}

	vac, err := proxmoxcsi.ExtractModifyVolumeParameters(vacParams)
	require.NoError(err, "failed to translate volumeattributesclass %s parameters", vacName)

	vacOptions := vac.ToCFG()

	createVolumeAttributesClass(f, vacName, vacParams)

	// 1. Attach the volume, then change its attributes while attached.
	pvc, pv := createStatefulSet(f, stsName)
	podName := stsName + "-0"

	applyVolumeAttributesClass(f, pvc.Name, vacName)

	node := getPodNode(f, podName)

	ctx, cancel = f.Context()
	gotOptions, err := framework.VolumeDiskOptions(ctx, pxPool, node, pv)

	cancel()
	require.NoError(err, "failed to read proxmox disk options for pvc %s", pvc.Name)

	for key, wantValue := range vacOptions {
		require.Equal(wantValue, gotOptions[key],
			"vm disk option %s does not match volumeattributesclass %s before reattaching pvc %s", key, vacName, pvc.Name)
	}

	// 2. Detach: scale to zero and wait for the disk to leave the VM.
	// Waiting for the pod alone is not enough - a pod recreated on the same
	// node before the detach starts would keep using the existing attachment.
	scaleStatefulSet(f, stsName, 0)

	done := f.Step("waiting for pod %s to be deleted", podName)
	ctx, cancel = f.Context()
	err = framework.WaitForPodGone(ctx, f.Client.Clientset, f.Namespace, podName, f.Config.Timeout)

	cancel()
	done()
	require.NoError(err, "pod %s was not deleted after scaling down", podName)

	done = f.Step("waiting for pv %s to be detached", pv.Name)
	ctx, cancel = f.Context()
	err = framework.WaitForPVDetached(ctx, f.Client.Clientset, pv.Name, f.Config.Timeout)

	cancel()
	done()
	require.NoError(err, "pv %s was not detached after scaling down", pv.Name)

	// 3. Attach again. The pod may land on another node, so look it up anew.
	scaleStatefulSet(f, stsName, 1)
	waitPodReady(f, podName)

	node = getPodNode(f, podName)

	ctx, cancel = f.Context()
	gotOptions, err = framework.VolumeDiskOptions(ctx, pxPool, node, pv)

	cancel()
	require.NoError(err, "failed to read proxmox disk options for pvc %s after reattaching it", pvc.Name)

	// 4. Kubernetes must still report the class as current, and the disk must
	// agree with it: the StorageClass options, overridden by the class.
	ctx, cancel = f.Context()
	pvc, err = f.Client.Clientset.CoreV1().PersistentVolumeClaims(f.Namespace).Get(ctx, pvc.Name, metav1.GetOptions{})

	cancel()
	require.NoError(err, "failed to get pvc after reattaching it")
	require.NotNil(pvc.Status.CurrentVolumeAttributesClassName, "pvc %s lost its volumeattributesclass after reattach", pvc.Name)
	require.Equal(vacName, *pvc.Status.CurrentVolumeAttributesClassName, "pvc %s changed its volumeattributesclass after reattach", pvc.Name)

	wantOptions := maps.Clone(scOptions)
	maps.Copy(wantOptions, vacOptions)

	// Compare as maps, so a failure lists every option that differs.
	finalOptions := map[string]string{}

	for key := range wantOptions {
		if value, ok := gotOptions[key]; ok {
			finalOptions[key] = value
		}
	}

	require.Equal(wantOptions, finalOptions,
		"vm disk options do not match volumeattributesclass %s over storageclass %s after reattaching pvc %s", vacName, sc.Name, pvc.Name)

	f.Logf("vm disk options for pvc %s still match volumeattributesclass %s after reattach: %v", pvc.Name, vacName, gotOptions)
}

// createVolumeAttributesClass creates a VolumeAttributesClass owned by the
// test and deletes it on cleanup.
func createVolumeAttributesClass(f *framework.Framework, name string, parameters map[string]string) {
	f.T.Helper()

	client := f.Client.Clientset.StorageV1().VolumeAttributesClasses()

	f.Logf("creating volumeattributesclass %s (parameters=%v)", name, parameters)

	ctx, cancel := f.Context()
	defer cancel()

	_, err := client.Create(ctx, framework.NewVolumeAttributesClass(name, proxmoxcsi.DriverName, parameters), metav1.CreateOptions{})
	require.NoError(f.T, err, "failed to create volumeattributesclass %s", name)

	f.T.Cleanup(func() {
		f.Logf("deleting volumeattributesclass %s", name)

		ctx, cancel := f.Context()
		defer cancel()

		if err := client.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			f.Logf("failed to delete volumeattributesclass %s: %v", name, err)
		}
	})
}

// createStatefulSet creates a single-replica StatefulSet, waits for its pod
// to be ready and returns the pod's bound PVC and PV.
func createStatefulSet(f *framework.Framework, name string) (*corev1.PersistentVolumeClaim, *corev1.PersistentVolume) {
	f.T.Helper()

	const size = "1Gi"

	f.Logf("creating statefulset %s (storageClass=%s size=%s replicas=1)", name, f.Config.StorageClass, size)

	sts := framework.NewTestStatefulSet(framework.StatefulSetOptions{
		Name:         name,
		Namespace:    f.Namespace,
		StorageClass: f.Config.StorageClass,
		Replicas:     1,
		Size:         size,
	})

	ctx, cancel := f.Context()
	_, err := f.Client.Clientset.AppsV1().StatefulSets(f.Namespace).Create(ctx, sts, metav1.CreateOptions{})

	cancel()
	require.NoError(f.T, err, "failed to create statefulset")

	waitPodReady(f, name+"-0")

	pvcName := framework.StatefulSetPVCName(name, 0)

	done := f.Step("waiting for pvc %s to bind", pvcName)
	ctx, cancel = f.Context()
	pvc, pv, err := framework.WaitForPVCBound(ctx, f.Client.Clientset, f.Namespace, pvcName, f.Config.Timeout)

	cancel()
	done()
	require.NoError(f.T, err, "pvc %s never became bound", pvcName)
	require.Equal(f.T, proxmoxcsi.DriverName, pv.Spec.CSI.Driver, "pv %s was not provisioned by this driver", pv.Name)

	return pvc, pv
}

// scaleStatefulSet sets the StatefulSet's replica count, without waiting for
// its pods.
func scaleStatefulSet(f *framework.Framework, name string, replicas int32) {
	f.T.Helper()

	client := f.Client.Clientset.AppsV1().StatefulSets(f.Namespace)

	f.Logf("scaling statefulset %s to %d replicas", name, replicas)

	ctx, cancel := f.Context()
	defer cancel()

	sts, err := client.Get(ctx, name, metav1.GetOptions{})
	require.NoError(f.T, err, "failed to get statefulset %s", name)

	sts.Spec.Replicas = &replicas

	_, err = client.Update(ctx, sts, metav1.UpdateOptions{})
	require.NoError(f.T, err, "failed to scale statefulset %s to %d replicas", name, replicas)
}

func waitPodReady(f *framework.Framework, name string) {
	f.T.Helper()

	defer f.Step("waiting for pod %s to be ready", name)()

	ctx, cancel := f.Context()
	defer cancel()

	_, err := framework.WaitForPodReady(ctx, f.Client.Clientset, f.Namespace, name, f.Config.Timeout)
	require.NoError(f.T, err, "pod %s never became ready", name)
}

// getPodNode returns the node the pod is currently scheduled to.
func getPodNode(f *framework.Framework, podName string) *corev1.Node {
	f.T.Helper()

	ctx, cancel := f.Context()
	defer cancel()

	pod, err := f.Client.Clientset.CoreV1().Pods(f.Namespace).Get(ctx, podName, metav1.GetOptions{})
	require.NoError(f.T, err, "failed to get pod %s", podName)

	node, err := f.Client.Clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
	require.NoError(f.T, err, "failed to get node %s", pod.Spec.NodeName)

	return node
}

// applyVolumeAttributesClass points the PVC at the VolumeAttributesClass and
// waits for it to converge.
func applyVolumeAttributesClass(f *framework.Framework, pvcName, className string) {
	f.T.Helper()

	client := f.Client.Clientset.CoreV1().PersistentVolumeClaims(f.Namespace)

	f.Logf("modifying pvc %s to volumeattributesclass %s", pvcName, className)

	ctx, cancel := f.Context()
	pvc, err := client.Get(ctx, pvcName, metav1.GetOptions{})

	cancel()
	require.NoError(f.T, err, "failed to get pvc %s", pvcName)

	pvc.Spec.VolumeAttributesClassName = &className

	ctx, cancel = f.Context()
	_, err = client.Update(ctx, pvc, metav1.UpdateOptions{})

	cancel()
	require.NoError(f.T, err, "failed to patch pvc %s to volumeattributesclass %s", pvcName, className)

	done := f.Step("waiting for pvc %s to converge to volumeattributesclass %s", pvcName, className)
	ctx, cancel = f.Context()
	_, err = framework.WaitForPVCVolumeAttributesClass(ctx, f.Client.Clientset, f.Namespace, pvcName, className, f.Config.Timeout)

	cancel()
	done()
	require.NoError(f.T, err, "pvc %s did not converge to volumeattributesclass %s", pvcName, className)

	f.Logf("pvc %s now reports currentVolumeAttributesClassName=%s", pvcName, className)
}
