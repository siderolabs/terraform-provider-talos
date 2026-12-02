// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/constants"
)

// TestTalosClusterUpgradeOptionsImages is the red-phase test for the
// private-registry case: upgrade-k8s used to hardcode the registry.k8s.io and
// ghcr.io repositories, rewriting the repositories set in the machine config.
// The repositories must now come from the node's machine config, without the
// tag (upgrade-k8s appends ":v<version>").
func TestTalosClusterUpgradeOptionsImages(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		want   map[string]string
		name   string
		config string
	}{
		{
			name: "defaults",
			config: `version: v1alpha1
machine:
  type: controlplane
cluster:
  clusterName: test
`,
			want: map[string]string{
				"kubelet":            constants.KubeletImage,
				"apiserver":          constants.KubernetesAPIServerImage,
				"controller-manager": constants.KubernetesControllerManagerImage,
				"scheduler":          constants.KubernetesSchedulerImage,
				"proxy":              constants.KubeProxyImage,
			},
		},
		{
			name: "overridden",
			config: `version: v1alpha1
machine:
  type: controlplane
  kubelet:
    image: registry.example.com/siderolabs/kubelet:v1.35.4
cluster:
  clusterName: test
  apiServer:
    image: registry.example.com/kube-apiserver:v1.35.4
  controllerManager:
    image: registry.example.com:5000/kube-controller-manager:v1.35.4
  scheduler:
    image: registry.example.com/kube-scheduler:v1.35.4@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  proxy:
    image: registry.example.com/kube-proxy@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`,
			want: map[string]string{
				"kubelet":            "registry.example.com/siderolabs/kubelet",
				"apiserver":          "registry.example.com/kube-apiserver",
				"controller-manager": "registry.example.com:5000/kube-controller-manager",
				"scheduler":          "registry.example.com/kube-scheduler",
				"proxy":              "registry.example.com/kube-proxy",
			},
		},
		{
			// Talos 1.14 documents take precedence over the v1alpha1 images.
			name: "documents",
			config: `version: v1alpha1
machine:
  type: controlplane
  kubelet:
    image: v1alpha1.example.com/siderolabs/kubelet:v1.35.4
cluster:
  clusterName: test
  apiServer:
    image: v1alpha1.example.com/kube-apiserver:v1.35.4
  controllerManager:
    image: v1alpha1.example.com/kube-controller-manager:v1.35.4
  scheduler:
    image: v1alpha1.example.com/kube-scheduler:v1.35.4
  proxy:
    image: v1alpha1.example.com/kube-proxy:v1.35.4
---
apiVersion: v1alpha1
kind: KubeletConfig
image: registry.example.com/siderolabs/kubelet:v1.35.4
---
apiVersion: v1alpha1
kind: KubeAPIServerConfig
image: registry.example.com/kube-apiserver:v1.35.4
---
apiVersion: v1alpha1
kind: KubeControllerManagerConfig
image: registry.example.com:5000/kube-controller-manager:v1.35.4
---
apiVersion: v1alpha1
kind: KubeSchedulerConfig
image: registry.example.com/kube-scheduler:v1.35.4@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
---
apiVersion: v1alpha1
kind: KubeProxyConfig
image: registry.example.com/kube-proxy@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`,
			want: map[string]string{
				"kubelet":            "registry.example.com/siderolabs/kubelet",
				"apiserver":          "registry.example.com/kube-apiserver",
				"controller-manager": "registry.example.com:5000/kube-controller-manager",
				"scheduler":          "registry.example.com/kube-scheduler",
				"proxy":              "registry.example.com/kube-proxy",
			},
		},
		{
			name: "documents without v1alpha1",
			config: `apiVersion: v1alpha1
kind: KubeletConfig
image: registry.example.com/siderolabs/kubelet:v1.35.4
---
apiVersion: v1alpha1
kind: KubeAPIServerConfig
image: registry.example.com/kube-apiserver:v1.35.4
`,
			want: map[string]string{
				"kubelet":            "registry.example.com/siderolabs/kubelet",
				"apiserver":          "registry.example.com/kube-apiserver",
				"controller-manager": constants.KubernetesControllerManagerImage,
				"scheduler":          constants.KubernetesSchedulerImage,
				"proxy":              constants.KubeProxyImage,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := configloader.NewFromBytes([]byte(tc.config))
			if err != nil {
				t.Fatal(err)
			}

			opts := talosClusterUpgradeOptions("10.0.0.1", cfg)

			for name, got := range map[string]string{
				"kubelet":            opts.KubeletImage,
				"apiserver":          opts.APIServerImage,
				"controller-manager": opts.ControllerManagerImage,
				"scheduler":          opts.SchedulerImage,
				"proxy":              opts.ProxyImage,
			} {
				if got != tc.want[name] {
					t.Errorf("%s image: got %q, want %q", name, got, tc.want[name])
				}
			}

			if !opts.PrePullImages {
				t.Error("PrePullImages: got false, want true")
			}

			if opts.ControlPlaneEndpoint != "10.0.0.1" {
				t.Errorf("ControlPlaneEndpoint: got %q", opts.ControlPlaneEndpoint)
			}
		})
	}
}

func TestImageRepositoryOr(t *testing.T) {
	t.Parallel()

	const def = "registry.k8s.io/kube-apiserver"

	if got := imageRepositoryOr(nil, def); got != def {
		t.Errorf("nil component: got %q, want %q", got, def)
	}

	if got := imageRepositoryOr(staticImage(""), def); got != def {
		t.Errorf("empty image: got %q, want %q", got, def)
	}
}

type staticImage string

func (s staticImage) Image() string { return string(s) }
