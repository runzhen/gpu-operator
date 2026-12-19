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

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	mock_client "github.com/ROCm/gpu-operator/internal/client"
	"github.com/ROCm/gpu-operator/internal/test"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("prebuilt driver install", func() {
	const image = "registry.example/amdgpu-kmod:v1"
	devConfig := &amdv1alpha1.DeviceConfig{
		ObjectMeta: metav1.ObjectMeta{Name: devConfigName, Namespace: devConfigNamespace, UID: "uid"},
		Spec: amdv1alpha1.DeviceConfigSpec{
			CommonConfig: amdv1alpha1.CommonConfigSpec{
				ImageRegistrySecrets: []v1.LocalObjectReference{{Name: "pull-secret"}},
			},
		},
	}
	const bootID = "boot-2"
	nodeInBoot := func(installedImage, installedBoot string) *v1.Node {
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node"}}
		node.Status.NodeInfo.BootID = bootID
		if installedImage != "" {
			node.Annotations = map[string]string{
				PrebuiltDriverImageAnnotation:  installedImage,
				PrebuiltDriverBootIDAnnotation: installedBoot,
			}
		}
		return node
	}
	nodeWith := func(installedImage string) *v1.Node { return nodeInBoot(installedImage, bootID) }
	podIn := func(podImage, podBoot string, phase v1.PodPhase) *v1.Pod {
		node := nodeWith("")
		node.Status.NodeInfo.BootID = podBoot
		pod := newPrebuiltDriverPod(devConfig, node, podImage)
		pod.Status.Phase = phase
		return pod
	}
	podWith := func(podImage string, phase v1.PodPhase) *v1.Pod { return podIn(podImage, bootID, phase) }

	DescribeTable("decides the per-node action",
		func(node *v1.Node, pod *v1.Pod, want prebuiltDriverAction) {
			Expect(prebuiltDriverActionFor(node, pod, image)).To(Equal(want))
		},
		Entry("installed in current boot, no pod", nodeWith(image), nil, prebuiltDriverDone),
		Entry("not installed, no pod", nodeWith(""), nil, prebuiltDriverCreatePod),
		Entry("older image installed, no pod", nodeWith("old"), nil, prebuiltDriverCreatePod),
		Entry("installed before reboot, no pod", nodeInBoot(image, "boot-1"), nil, prebuiltDriverCreatePod),
		Entry("pod running", nodeWith(""), podWith(image, v1.PodRunning), prebuiltDriverWait),
		Entry("pod pending", nodeWith(""), podWith(image, v1.PodPending), prebuiltDriverWait),
		Entry("pod succeeded", nodeWith(""), podWith(image, v1.PodSucceeded), prebuiltDriverMarkInstalled),
		Entry("pod succeeded in previous boot", nodeInBoot(image, "boot-1"), podIn(image, "boot-1", v1.PodSucceeded), prebuiltDriverDeletePod),
		Entry("pod failed", nodeWith(""), podWith(image, v1.PodFailed), prebuiltDriverDeletePod),
		Entry("pod uses stale image", nodeWith(""), podWith("old", v1.PodRunning), prebuiltDriverDeletePod),
		Entry("leftover pod on installed node", nodeWith(image), podWith(image, v1.PodSucceeded), prebuiltDriverDeletePod),
		Entry("pod terminating", nodeWith(""), func() *v1.Pod {
			pod := podWith(image, v1.PodRunning)
			pod.DeletionTimestamp = &metav1.Time{}
			return pod
		}(), prebuiltDriverWait),
	)

	DescribeTable("applies only when the operator does not manage the driver otherwise",
		func(enable *bool, driverType string, want bool) {
			dc := devConfig.DeepCopy()
			dc.Spec.Driver.Enable = enable
			dc.Spec.Driver.DriverType = driverType
			Expect(prebuiltDriverApplies(dc)).To(Equal(want))
		},
		Entry("driver enable omitted (CRD default true)", nil, "", false),
		Entry("driver disabled", ptr.To(false), utils.DriverTypeContainer, true),
		Entry("KMM-managed driver", ptr.To(true), utils.DriverTypeContainer, false),
		Entry("vf passthrough", ptr.To(false), utils.DriverTypeVFPassthrough, false),
		Entry("pf passthrough", nil, utils.DriverTypePFPassthrough, false),
	)

	It("builds a one-shot privileged pod pinned to the node that uses the image entrypoint", func() {
		pod := newPrebuiltDriverPod(devConfig, nodeWith(""), image)
		Expect(pod.Namespace).To(Equal(devConfigNamespace))
		Expect(pod.Labels).To(HaveKeyWithValue(prebuiltDriverLabelKey, devConfigName))
		Expect(pod.Spec.NodeName).To(Equal("gpu-node"))
		Expect(pod.Annotations).To(HaveKeyWithValue(PrebuiltDriverBootIDAnnotation, bootID))
		Expect(pod.Spec.RestartPolicy).To(Equal(v1.RestartPolicyOnFailure))
		Expect(pod.Spec.ImagePullSecrets).To(Equal([]v1.LocalObjectReference{{Name: "pull-secret"}}))
		Expect(pod.Spec.Tolerations).To(ConsistOf(v1.Toleration{Operator: v1.TolerationOpExists}))
		Expect(pod.Spec.Containers).To(HaveLen(1))
		c := pod.Spec.Containers[0]
		Expect(c.Image).To(Equal(image))
		Expect(c.Command).To(BeEmpty())
		Expect(c.Args).To(BeEmpty())
		Expect(*c.SecurityContext.Privileged).To(BeTrue())
		Expect(*c.SecurityContext.RunAsUser).To(BeZero())

		hostPaths := map[string]string{}
		for _, vol := range pod.Spec.Volumes {
			hostPaths[vol.Name] = vol.HostPath.Path
		}
		mounts := map[string]string{}
		for _, m := range c.VolumeMounts {
			mounts[m.MountPath] = hostPaths[m.Name]
			Expect(m.ReadOnly).To(Equal(m.MountPath == "/lib/modules" || m.MountPath == "/dev"))
		}
		Expect(mounts).To(Equal(map[string]string{
			"/host/opt/lib/modules": "/opt/lib/modules",
			"/lib/modules":          "/lib/modules",
			"/lib/firmware/updates": "/lib/firmware/updates",
			"/etc/modprobe.d":       "/etc/modprobe.d",
			"/dev":                  "/dev",
			"/sys":                  "/sys",
		}))
	})

	Describe("handlePrebuiltDriverInstall", func() {
		var (
			kubeClient    *mock_client.MockClient
			enabledConfig = func() *amdv1alpha1.DeviceConfig {
				dc := devConfig.DeepCopy()
				dc.Spec.Driver.Enable = ptr.To(false)
				dc.Spec.Driver.PrebuiltDriverImage = image
				return dc
			}()
			ctx   = context.Background()
			nodes *v1.NodeList
		)
		expectPods := func(pods ...v1.Pod) {
			kubeClient.EXPECT().List(ctx, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
					list.(*v1.PodList).Items = pods
					return nil
				})
		}

		BeforeEach(func() {
			kubeClient = mock_client.NewMockClient(gomock.NewController(GinkgoT()))
			nodes = &v1.NodeList{Items: []v1.Node{*nodeWith("")}}
		})

		It("does nothing when disabled", func() {
			dcrh := newDeviceConfigReconcilerHelper(kubeClient, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, true)
			expectPods()
			res, err := dcrh.handlePrebuiltDriverInstall(ctx, devConfig, nodes)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())
		})

		It("creates an owned install pod and requeues", func() {
			dcrh := newDeviceConfigReconcilerHelper(kubeClient, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, true)
			testScheme, err := test.TestScheme()
			Expect(err).NotTo(HaveOccurred())
			expectPods()
			kubeClient.EXPECT().Scheme().Return(testScheme)
			var created *v1.Pod
			kubeClient.EXPECT().Create(ctx, gomock.Any()).DoAndReturn(
				func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
					created = obj.(*v1.Pod)
					return nil
				})

			res, err := dcrh.handlePrebuiltDriverInstall(ctx, enabledConfig, nodes)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(prebuiltDriverRequeueInterval))
			Expect(created.Spec.NodeName).To(Equal("gpu-node"))
			Expect(created.OwnerReferences).To(HaveLen(1))
			Expect(created.OwnerReferences[0].Name).To(Equal(devConfigName))
		})

		It("annotates the node and deletes the pod after success", func() {
			dcrh := newDeviceConfigReconcilerHelper(kubeClient, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, true)
			expectPods(*podWith(image, v1.PodSucceeded))
			gomock.InOrder(
				kubeClient.EXPECT().Patch(ctx, gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
						Expect(obj.GetAnnotations()).To(And(
							HaveKeyWithValue(PrebuiltDriverImageAnnotation, image),
							HaveKeyWithValue(PrebuiltDriverBootIDAnnotation, bootID)))
						return nil
					}),
				kubeClient.EXPECT().Delete(ctx, gomock.Any()).Return(nil),
			)

			res, err := dcrh.handlePrebuiltDriverInstall(ctx, enabledConfig, nodes)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())
		})

		It("removes install pods on nodes that are no longer selected", func() {
			dcrh := newDeviceConfigReconcilerHelper(kubeClient, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, true)
			removed := nodeWith("")
			removed.Name = "removed-node"
			stale := newPrebuiltDriverPod(devConfig, removed, image)
			nodes.Items[0] = *nodeWith(image)
			expectPods(*stale)
			kubeClient.EXPECT().Delete(ctx, gomock.Any()).Return(nil)

			res, err := dcrh.handlePrebuiltDriverInstall(ctx, enabledConfig, nodes)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())
		})
	})
})
