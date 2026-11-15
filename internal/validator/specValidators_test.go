/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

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

package validator

import (
	"context"
	"strings"
	"testing"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("ValidateDriverSpec prebuilt image", func() {
	enabled, disabled := true, false
	validDriver := func() amdv1alpha1.DriverSpec {
		return amdv1alpha1.DriverSpec{
			Enable: &enabled, SkipBuild: true,
			UseImage: "registry.example.com/driver:Prebuilt-1", Version: "30.20.1",
			ImageBuild: amdv1alpha1.ImageBuildSpec{BaseImageRegistry: "docker.io"},
		}
	}
	validate := func(driver amdv1alpha1.DriverSpec) error {
		return ValidateDriverSpec(context.Background(), nil, &amdv1alpha1.DeviceConfig{
			Spec: amdv1alpha1.DeviceConfigSpec{Driver: driver},
		})
	}

	It("accepts explicit tags and digests without consulting build registries", func() {
		for _, image := range []string{
			"registry.example.com:5000/driver:Prebuilt-1",
			"driver:prebuilt",
			"registry.example.com/driver@sha256:" + strings.Repeat("a", 64),
			"registry.example.com/driver:prebuilt@sha256:" + strings.Repeat("a", 64),
			"registry.example.com/driver@sha512:" + strings.Repeat("b", 128),
		} {
			driver := validDriver()
			driver.UseImage = image
			Expect(validate(driver)).To(Succeed(), image)
		}
	})

	DescribeTable("rejects incompatible settings",
		func(change func(*amdv1alpha1.DriverSpec), field string) {
			driver := validDriver()
			change(&driver)
			err := validate(driver)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(field))
		},
		Entry("missing skipBuild", func(d *amdv1alpha1.DriverSpec) { d.SkipBuild = false }, "skipBuild"),
		Entry("missing version", func(d *amdv1alpha1.DriverSpec) { d.Version = "" }, "version"),
		Entry("disabled driver", func(d *amdv1alpha1.DriverSpec) { d.Enable = &disabled }, "enabled"),
		Entry("PF passthrough", func(d *amdv1alpha1.DriverSpec) { d.DriverType = utils.DriverTypePFPassthrough }, "pf-passthrough"),
		Entry("signing key only", func(d *amdv1alpha1.DriverSpec) { d.ImageSign.KeySecret = &v1.LocalObjectReference{Name: "key"} }, "imageSign"),
		Entry("signing cert only", func(d *amdv1alpha1.DriverSpec) { d.ImageSign.CertSecret = &v1.LocalObjectReference{Name: "cert"} }, "imageSign"),
		Entry("source builds", func(d *amdv1alpha1.DriverSpec) { d.UseSourceImage = &enabled }, "build settings"),
		Entry("custom installer", func(d *amdv1alpha1.DriverSpec) { d.AMDGPUInstallerRepoURL = "https://example.com" }, "build settings"),
		Entry("custom base registry", func(d *amdv1alpha1.DriverSpec) { d.ImageBuild.BaseImageRegistry = "example.com" }, "build settings"),
		Entry("custom source repository", func(d *amdv1alpha1.DriverSpec) { d.ImageBuild.SourceImageRepo = "example.com/source" }, "build settings"),
		Entry("custom package repository", func(d *amdv1alpha1.DriverSpec) { d.ImageBuild.PackageRepoURL = "https://example.com" }, "build settings"),
		Entry("custom GPG key", func(d *amdv1alpha1.DriverSpec) { d.ImageBuild.GPGKeyURL = "https://example.com/key" }, "build settings"),
		Entry("base registry TLS override", func(d *amdv1alpha1.DriverSpec) { d.ImageBuild.BaseImageRegistryTLS.Insecure = &enabled }, "build settings"),
	)

	It("rejects missing, untagged, malformed and templated image references", func() {
		for _, image := range []string{
			"", "registry.example.com/driver", "registry.example.com:5000/driver",
			"registry.example.com/driver@sha256:bad", "registry.example.com/driver:${KERNEL_FULL_VERSION}",
			"registry.example.com/$MOD_NAMESPACE/driver:latest", "https://registry.example.com/driver:latest",
			"registry.example.com/driver:with space",
		} {
			driver := validDriver()
			driver.UseImage = image
			Expect(validate(driver)).ToNot(Succeed(), image)
		}
	})
})

func TestValidator(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Validator Suite")
}

var _ = Describe("ValidateDevicePluginSpec", func() {
	enabled := true

	// No ImageRegistrySecret, so the client is never reached.
	validate := func(args map[string]string) error {
		return ValidateDevicePluginSpec(context.Background(), nil, &amdv1alpha1.DeviceConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "test-namespace"},
			Spec: amdv1alpha1.DeviceConfigSpec{
				DevicePlugin: amdv1alpha1.DevicePluginSpec{
					EnableDevicePlugin:    &enabled,
					DevicePluginArguments: args,
				},
			},
		})
	}

	DescribeTable("accepts every naming strategy the device plugin implements",
		func(strategy string) {
			Expect(validate(map[string]string{utils.ResourceNamingStrategyFlag: strategy})).To(Succeed())
		},
		Entry("single", utils.SingleStrategy),
		Entry("mixed", utils.MixedStrategy),
		Entry("product", utils.ProductStrategy),
	)

	It("rejects a strategy the device plugin would exit on", func() {
		err := validate(map[string]string{utils.ResourceNamingStrategyFlag: "partition"})
		Expect(err).To(HaveOccurred())
		// Match the rejected flag and value rather than the message's prose,
		// whose capitalisation has already changed once upstream.
		Expect(err.Error()).To(ContainSubstring("resource_naming_strategy=partition"))
	})

	It("rejects an unknown flag", func() {
		Expect(validate(map[string]string{"resource_naming": utils.SingleStrategy})).ToNot(Succeed())
	})
})

var _ = Describe("ValidateDriverSpec passthrough requirements", func() {
	enabled := true

	validate := func(driverType, version string, selector map[string]string) error {
		return ValidateDriverSpec(context.Background(), nil, &amdv1alpha1.DeviceConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "test-namespace"},
			Spec: amdv1alpha1.DeviceConfigSpec{
				Selector: selector,
				Driver: amdv1alpha1.DriverSpec{
					Enable:     &enabled,
					DriverType: driverType,
					Version:    version,
					ImageBuild: amdv1alpha1.ImageBuildSpec{BaseImageRegistry: "test-registry"},
				},
			},
		})
	}

	It("requires an explicit GIM version for enabled VF passthrough", func() {
		err := validate(utils.DriverTypeVFPassthrough, "", map[string]string{
			utils.NodeFeatureLabelAmdGpu: "true",
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.driver.version"))
	})

	It("requires a selector for enabled VF passthrough", func() {
		err := validate(utils.DriverTypeVFPassthrough, "9.3.0.K", nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.selector"))
	})

	It("requires a selector for enabled PF passthrough", func() {
		err := validate(utils.DriverTypePFPassthrough, "", nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.selector"))
	})

	It("accepts enabled VF passthrough with selector and version", func() {
		Expect(validate(utils.DriverTypeVFPassthrough, "9.3.0.K", map[string]string{
			utils.NodeFeatureLabelAmdGpu: "true",
		})).To(Succeed())
	})

	It("validates VFIO device IDs", func() {
		sel := map[string]string{utils.NodeFeatureLabelAmdGpu: "true"}
		check := func(ids ...string) error {
			return ValidateDriverSpec(context.Background(), nil, &amdv1alpha1.DeviceConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "test-namespace"},
				Spec: amdv1alpha1.DeviceConfigSpec{
					Selector: sel,
					Driver: amdv1alpha1.DriverSpec{
						Enable:     &enabled,
						DriverType: utils.DriverTypeVFPassthrough,
						Version:    "9.3.0.K",
						VFIOConfig: amdv1alpha1.VFIOConfigSpec{DeviceIDs: ids},
						ImageBuild: amdv1alpha1.ImageBuildSpec{BaseImageRegistry: "test-registry"},
					},
				},
			})
		}
		Expect(check("74b5", "74B5", "0x74b5")).To(Succeed())
		for _, bad := range []string{"", "0x", "xyz1", "74b5x", "12345", "75b3; echo injected"} {
			Expect(check(bad)).To(HaveOccurred(), bad)
		}
	})

	It("does not add passthrough requirements to the container driver", func() {
		Expect(validate(utils.DriverTypeContainer, "", nil)).To(Succeed())
	})
})
