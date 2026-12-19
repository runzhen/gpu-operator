/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the \"License\");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an \"AS IS\" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
)

const (
	// PrebuiltDriverImageAnnotation records the installer image that completed on a node.
	PrebuiltDriverImageAnnotation = "amd.com/prebuilt-driver-image"
	// PrebuiltDriverBootIDAnnotation records the node boot the driver was loaded in;
	// on nodes it marks the installed boot, on install pods the boot they were created for.
	PrebuiltDriverBootIDAnnotation = "amd.com/prebuilt-driver-boot-id"
	prebuiltDriverLabelKey         = "amd.com/prebuilt-driver-install"
	prebuiltDriverPodSuffix        = "-prebuilt-driver-install-"
	prebuiltDriverContainerName    = "driver-install"
	prebuiltDriverServiceAccount   = "amd-gpu-operator-kmm-device-plugin"
	prebuiltDriverRequeueInterval  = 15 * time.Second
)

type prebuiltDriverAction int

const (
	prebuiltDriverDone prebuiltDriverAction = iota
	prebuiltDriverCreatePod
	prebuiltDriverWait
	prebuiltDriverMarkInstalled
	prebuiltDriverDeletePod
)

// prebuiltDriverInstalled reports whether the image was loaded during the node's current boot.
// Loaded kernel modules do not survive a reboot, so a new boot ID requires another run.
func prebuiltDriverInstalled(node *v1.Node, image string) bool {
	return node.Annotations[PrebuiltDriverImageAnnotation] == image &&
		node.Annotations[PrebuiltDriverBootIDAnnotation] == node.Status.NodeInfo.BootID
}

// prebuiltDriverActionFor decides the next step for one node.
func prebuiltDriverActionFor(node *v1.Node, pod *v1.Pod, image string) prebuiltDriverAction {
	installed := prebuiltDriverInstalled(node, image)
	switch {
	case pod == nil && installed:
		return prebuiltDriverDone
	case pod == nil:
		return prebuiltDriverCreatePod
	case pod.DeletionTimestamp != nil:
		return prebuiltDriverWait
	case installed,
		prebuiltDriverPodImage(pod) != image,
		pod.Annotations[PrebuiltDriverBootIDAnnotation] != node.Status.NodeInfo.BootID,
		pod.Status.Phase == v1.PodFailed:
		return prebuiltDriverDeletePod
	case pod.Status.Phase == v1.PodSucceeded:
		return prebuiltDriverMarkInstalled
	default:
		return prebuiltDriverWait
	}
}

func prebuiltDriverPodImage(pod *v1.Pod) string {
	for _, c := range pod.Spec.Containers {
		if c.Name == prebuiltDriverContainerName {
			return c.Image
		}
	}
	return ""
}

// prebuiltDriverApplies reports whether the installer may run for this DeviceConfig.
// It is mutually exclusive with KMM driver management (enforced by validation) and
// skipped for passthrough drivers. The CRD defaults an omitted driver.enable to true.
func prebuiltDriverApplies(devConfig *amdv1alpha1.DeviceConfig) bool {
	if devConfig.Spec.Driver.Enable == nil || *devConfig.Spec.Driver.Enable {
		return false
	}
	switch devConfig.Spec.Driver.DriverType {
	case utils.DriverTypeVFPassthrough, utils.DriverTypePFPassthrough:
		return false
	}
	return true
}

func newPrebuiltDriverPod(devConfig *amdv1alpha1.DeviceConfig, node *v1.Node, image string) *v1.Pod {
	hostPathDirectory := v1.HostPathDirectory
	hostPathDirectoryOrCreate := v1.HostPathDirectoryOrCreate
	hostPath := func(name, path string, pathType *v1.HostPathType) v1.Volume {
		return v1.Volume{
			Name:         name,
			VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: path, Type: pathType}},
		}
	}

	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        devConfig.Name + prebuiltDriverPodSuffix + node.Name,
			Namespace:   devConfig.Namespace,
			Labels:      map[string]string{prebuiltDriverLabelKey: devConfig.Name},
			Annotations: map[string]string{PrebuiltDriverBootIDAnnotation: node.Status.NodeInfo.BootID},
		},
		Spec: v1.PodSpec{
			NodeName:           node.Name,
			RestartPolicy:      v1.RestartPolicyOnFailure,
			PriorityClassName:  "system-node-critical",
			ServiceAccountName: prebuiltDriverServiceAccount,
			ImagePullSecrets:   append([]v1.LocalObjectReference{}, devConfig.Spec.CommonConfig.ImageRegistrySecrets...),
			// The installer must run on every selected GPU node, including tainted ones.
			Tolerations: []v1.Toleration{{Operator: v1.TolerationOpExists}},
			Containers: []v1.Container{
				{
					Name:  prebuiltDriverContainerName,
					Image: image,
					SecurityContext: &v1.SecurityContext{
						Privileged:   ptr.To(true),
						RunAsUser:    ptr.To(int64(0)),
						RunAsNonRoot: ptr.To(false),
					},
					VolumeMounts: []v1.VolumeMount{
						{Name: "driver-modules", MountPath: "/host/opt/lib/modules"},
						{Name: "host-modules", MountPath: "/lib/modules", ReadOnly: true},
						{Name: "driver-firmware", MountPath: "/lib/firmware/updates"},
						{Name: "driver-modprobe", MountPath: "/etc/modprobe.d"},
						{Name: "dev", MountPath: "/dev", ReadOnly: true},
						{Name: "sys", MountPath: "/sys"},
					},
				},
			},
			Volumes: []v1.Volume{
				hostPath("driver-modules", "/opt/lib/modules", &hostPathDirectoryOrCreate),
				hostPath("host-modules", "/lib/modules", &hostPathDirectory),
				hostPath("driver-firmware", "/lib/firmware/updates", &hostPathDirectoryOrCreate),
				hostPath("driver-modprobe", "/etc/modprobe.d", &hostPathDirectoryOrCreate),
				hostPath("dev", "/dev", &hostPathDirectory),
				hostPath("sys", "/sys", &hostPathDirectory),
			},
		},
	}
}

// handlePrebuiltDriverInstall runs a one-shot installer pod on each selected node
// that has not loaded the configured image in its current boot, then deletes the pod.
func (dcrh *deviceConfigReconcilerHelper) handlePrebuiltDriverInstall(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	podList := &v1.PodList{}
	if err := dcrh.client.List(ctx, podList, client.InNamespace(devConfig.Namespace),
		client.MatchingLabels{prebuiltDriverLabelKey: devConfig.Name}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list prebuilt driver install pods: %v", err)
	}
	podsByNode := make(map[string]*v1.Pod, len(podList.Items))
	for i := range podList.Items {
		podsByNode[podList.Items[i].Spec.NodeName] = &podList.Items[i]
	}

	image := devConfig.Spec.Driver.PrebuiltDriverImage
	enabled := image != "" && prebuiltDriverApplies(devConfig)
	if image != "" && !enabled {
		logger.Info("Skipping prebuilt driver install: driver is managed by KMM or uses passthrough",
			"namespace", devConfig.Namespace, "name", devConfig.Name)
	}

	var errs []error
	pending := false
	if enabled {
		for i := range nodes.Items {
			node := &nodes.Items[i]
			pod := podsByNode[node.Name]
			delete(podsByNode, node.Name)

			switch prebuiltDriverActionFor(node, pod, image) {
			case prebuiltDriverDone:
			case prebuiltDriverWait:
				pending = true
			case prebuiltDriverCreatePod:
				pending = true
				newPod := newPrebuiltDriverPod(devConfig, node, image)
				if err := controllerutil.SetControllerReference(devConfig, newPod, dcrh.client.Scheme()); err != nil {
					errs = append(errs, fmt.Errorf("failed to set owner on %s: %v", newPod.Name, err))
					continue
				}
				if err := dcrh.client.Create(ctx, newPod); err != nil && !k8serrors.IsAlreadyExists(err) {
					errs = append(errs, fmt.Errorf("failed to create %s: %v", newPod.Name, err))
					continue
				}
				logger.Info("Created prebuilt driver install pod", "node", node.Name, "pod", newPod.Name, "image", image)
			case prebuiltDriverMarkInstalled:
				updated := node.DeepCopy()
				if updated.Annotations == nil {
					updated.Annotations = map[string]string{}
				}
				updated.Annotations[PrebuiltDriverImageAnnotation] = image
				updated.Annotations[PrebuiltDriverBootIDAnnotation] = node.Status.NodeInfo.BootID
				if err := dcrh.client.Patch(ctx, updated, client.MergeFrom(node)); err != nil {
					pending = true
					errs = append(errs, fmt.Errorf("failed to mark node %s installed: %v", node.Name, err))
					continue
				}
				logger.Info("Prebuilt driver installed", "node", node.Name, "image", image, "bootID", node.Status.NodeInfo.BootID)
				errs = append(errs, dcrh.deletePrebuiltDriverPod(ctx, pod))
			case prebuiltDriverDeletePod:
				if !prebuiltDriverInstalled(node, image) {
					pending = true
				}
				errs = append(errs, dcrh.deletePrebuiltDriverPod(ctx, pod))
			}
		}
	}

	// Remove installer pods for nodes that are no longer selected or when disabled.
	for _, pod := range podsByNode {
		errs = append(errs, dcrh.deletePrebuiltDriverPod(ctx, pod))
	}

	if err := errors.Join(errs...); err != nil {
		return ctrl.Result{}, err
	}
	if pending {
		return ctrl.Result{RequeueAfter: prebuiltDriverRequeueInterval}, nil
	}
	return ctrl.Result{}, nil
}

func (dcrh *deviceConfigReconcilerHelper) deletePrebuiltDriverPod(ctx context.Context, pod *v1.Pod) error {
	if pod.DeletionTimestamp != nil {
		return nil
	}
	if err := dcrh.client.Delete(ctx, pod); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete %s: %v", pod.Name, err)
	}
	return nil
}
