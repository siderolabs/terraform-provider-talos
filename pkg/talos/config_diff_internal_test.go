// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// typedSecretSentinels are secrets Talos redacts: they must never show up in a diff.
var typedSecretSentinels = []string{
	"SENTINEL-MACHINE-TOKEN",
	"SENTINEL-CLUSTER-SECRET",
	"SENTINEL-REG-PASS",
}

// testMachineConfig renders a config holding every kind of secret: typed ones (redacted by
// Talos), free-form ones (masked by the provider) and multi-document ones. suffix makes the
// secret values differ between two renderings, wipe is a non-secret value.
func testMachineConfig(suffix string, wipe bool) string {
	cfg := `version: v1alpha1
machine:
  type: controlplane
  token: SENTINEL-MACHINE-TOKEN` + suffix + `
  files:
    - content: SENTINEL-FILE-CONTENT` + suffix + `
      path: /var/etc/example
      permissions: 0o644
      op: create
  env:
    HTTPS_PROXY: http://user:SENTINEL-PROXY-PASS` + suffix + `@proxy:3128
  nodeLabels:
    example: https://user:SENTINEL-URL-PASS` + suffix + `@example.com/path
  kubelet:
    extraArgs:
      example: SENTINEL-KUBELET-ARG` + suffix + `
  install:
    image: ghcr.io/siderolabs/installer:v1.15.0
    wipe: ` + boolString(wipe) + `
    extraKernelArgs:
      - example=SENTINEL-KARG` + suffix + `
  registries:
    config:
      registry.example.com:
        auth:
          username: user
          password: SENTINEL-REG-PASS` + suffix + `
cluster:
  secret: SENTINEL-CLUSTER-SECRET` + suffix + `
  apiServer:
    env:
      EXAMPLE: SENTINEL-APISERVER-ENV` + suffix + `
  inlineManifests:
    - name: example
      contents: SENTINEL-MANIFEST` + suffix + `
---
apiVersion: v1alpha1
kind: KubeExternalManifestConfig
name: example
url: https://example.com/manifest.yaml
headers:
  Authorization: Bearer SENTINEL-HEADER` + suffix + `
---
apiVersion: v1alpha1
kind: EnvironmentConfig
variables:
  EXAMPLE: SENTINEL-ENV-VAR` + suffix + `
---
apiVersion: v1alpha1
kind: EtcFileConfig
name: example
mode: 0o644
contents: SENTINEL-ETC-FILE` + suffix + `
---
apiVersion: v1alpha1
kind: KubeInlineManifestConfig
name: example
manifest: SENTINEL-STATIC-POD` + suffix + `
---
apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: example
environment:
  - EXAMPLE=SENTINEL-EXT-ENV` + suffix + `
`

	return cfg
}

func boolString(b bool) string {
	if b {
		return "true"
	}

	return "false"
}

func assertNoSentinel(t *testing.T, s string) {
	t.Helper()

	for _, sentinel := range typedSecretSentinels {
		assert.NotContains(t, s, sentinel, "secret leaked")
	}
}

func TestRedactedConfigDiffShowsNonSecretChanges(t *testing.T) {
	t.Parallel()

	diff, err := redactedConfigDiff([]byte(testMachineConfig("", false)), []byte(testMachineConfig("", true)))
	require.NoError(t, err)

	assert.Contains(t, diff, "-        wipe: false")
	assert.Contains(t, diff, "+        wipe: true")
}

func TestRedactedConfigDiffRedactsTheSecretsOfTalos(t *testing.T) {
	t.Parallel()

	// every secret differs between the two sides, and so does a non-secret value
	diff, err := redactedConfigDiff([]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", true)))
	require.NoError(t, err)

	assert.Contains(t, diff, "+        wipe: true")
	assertNoSentinel(t, diff)
}

func TestRedactedConfigDiffShowsOtherFields(t *testing.T) {
	t.Parallel()

	diff, err := redactedConfigDiff([]byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", false)))
	require.NoError(t, err)

	// only the secrets of Talos are redacted: the changes of env, files, headers, ... are shown
	assert.Contains(t, diff, "-        HTTPS_PROXY: http://user:SENTINEL-PROXY-PASS-OLD@proxy:3128")
	assert.Contains(t, diff, "+        HTTPS_PROXY: http://user:SENTINEL-PROXY-PASS-NEW@proxy:3128")
	assert.Contains(t, diff, "SENTINEL-HEADER-NEW")
	assertNoSentinel(t, diff)
}

func TestRedactedConfigDiffIdentical(t *testing.T) {
	t.Parallel()

	diff, err := redactedConfigDiff([]byte(testMachineConfig("", false)), []byte(testMachineConfig("", false)))
	require.NoError(t, err)
	assert.Empty(t, diff)
}

func TestRedactedConfigDiffInvalidInputDoesNotLeak(t *testing.T) {
	t.Parallel()

	invalid := "machine:\n  token: SENTINEL-MACHINE-TOKEN\n  unknownField: SENTINEL-CLUSTER-SECRET\n  : [\n"

	_, err := redactedConfigDiff([]byte(invalid), []byte(testMachineConfig("", false)))
	require.Error(t, err)
	assertNoSentinel(t, err.Error())

	_, err = redactedConfigDiff([]byte(testMachineConfig("", false)), []byte(invalid))
	require.Error(t, err)
	assertNoSentinel(t, err.Error())
}

func TestRedactedConfigDiffNilLiveConfig(t *testing.T) {
	t.Parallel()

	diff, err := redactedConfigDiff(nil, []byte(testMachineConfig("", false)))
	require.NoError(t, err)

	assert.Contains(t, diff, "+        wipe: false")
	assertNoSentinel(t, diff)
}

func TestTruncateConfigDiff(t *testing.T) {
	t.Parallel()

	lines := make([]string, 0, 500)
	for i := range 500 {
		lines = append(lines, "+line "+strings.Repeat("x", i%7))
	}

	out := truncateConfigDiff(strings.Join(lines, "\n"), 100)

	assert.Contains(t, out, "truncated")
	assert.LessOrEqual(t, strings.Count(out, "\n"), 102)

	short := "+a\n-b\n"
	assert.Equal(t, short, truncateConfigDiff(short, 100))
}

func TestConfigDiffWarning(t *testing.T) {
	t.Parallel()

	t.Run("the node is in the summary, so Terraform does not consolidate the warnings of several nodes", func(t *testing.T) {
		t.Parallel()

		summary1, _ := configDiffWarning("10.0.0.1", []byte(testMachineConfig("", false)), []byte(testMachineConfig("", true)), false)
		summary2, _ := configDiffWarning("10.0.0.2", []byte(testMachineConfig("", false)), []byte(testMachineConfig("", true)), false)

		assert.Contains(t, summary1, "10.0.0.1")
		assert.NotEqual(t, summary1, summary2)
	})

	t.Run("shows the redacted diff", func(t *testing.T) {
		t.Parallel()

		summary, detail := configDiffWarning("10.0.0.1", []byte(testMachineConfig("-OLD", false)), []byte(testMachineConfig("-NEW", true)), false)
		assert.Contains(t, detail, "+        wipe: true")
		assertNoSentinel(t, summary+detail)
	})

	t.Run("a change of the secrets only", func(t *testing.T) {
		t.Parallel()

		old := strings.ReplaceAll(testMachineConfig("", false), "SENTINEL-MACHINE-TOKEN", "SENTINEL-MACHINE-TOKEN-OLD")
		updated := strings.ReplaceAll(testMachineConfig("", false), "SENTINEL-MACHINE-TOKEN", "SENTINEL-MACHINE-TOKEN-NEW")

		_, detail := configDiffWarning("10.0.0.1", []byte(old), []byte(updated), false)
		assert.Contains(t, detail, "only secrets which are redacted changed")
		assertNoSentinel(t, detail)
	})

	t.Run("identical configurations are not reported as a change of the secrets", func(t *testing.T) {
		t.Parallel()

		// e.g. the first plan after an import, when the hash in the state is empty
		_, detail := configDiffWarning("10.0.0.1", []byte(testMachineConfig("", false)), []byte(testMachineConfig("", false)), false)
		assert.Contains(t, detail, "identical")
		assert.NotContains(t, detail, "secrets which are redacted changed")
	})

	t.Run("a difference which disappears in parsing is not reported as a change of the secrets", func(t *testing.T) {
		t.Parallel()

		live := testMachineConfig("", false)
		// an empty list and an empty map are dropped when Talos parses and encodes the configuration
		planned := strings.Replace(live, "machine:\n", "machine:\n  certSANs: []\n  sysctls: {}\n", 1)
		require.NotEqual(t, live, planned)

		_, detail := configDiffWarning("10.0.0.1", []byte(live), []byte(planned), false)
		assert.Contains(t, detail, "identical")
		assert.NotContains(t, detail, "secrets which are redacted changed")
	})

	t.Run("with ignore_kubernetes_upgrade_drift, a change of the Kubernetes image tags only is not shown", func(t *testing.T) {
		t.Parallel()

		withKubelet := func(tag string) []byte {
			return []byte(strings.Replace(testMachineConfig("", false), "  kubelet:\n",
				"  kubelet:\n    image: ghcr.io/siderolabs/kubelet:"+tag+"\n", 1))
		}

		// apply skips it: the hashes match once the tags are stripped
		_, detail := configDiffWarning("10.0.0.1", withKubelet("v1.36.1"), withKubelet("v1.36.0"), true)
		assert.Contains(t, detail, "identical, apart from the tags of the Kubernetes images, which apply does not change")
		assert.NotContains(t, detail, "kubelet:v1.36")

		// without the flag, apply applies it, so it is shown
		_, detail = configDiffWarning("10.0.0.1", withKubelet("v1.36.1"), withKubelet("v1.36.0"), false)
		assert.Contains(t, detail, "+        image: ghcr.io/siderolabs/kubelet:v1.36.0")

		// with the flag, any other change is still shown
		other := []byte(strings.Replace(string(withKubelet("v1.36.0")), "wipe: false", "wipe: true", 1))
		_, detail = configDiffWarning("10.0.0.1", withKubelet("v1.36.1"), other, true)
		assert.Contains(t, detail, "+        wipe: true")
	})

	t.Run("an invalid configuration does not leak", func(t *testing.T) {
		t.Parallel()

		_, detail := configDiffWarning("10.0.0.1", []byte("machine: [SENTINEL-MACHINE-TOKEN"), []byte(testMachineConfig("", false)), false)
		assert.Contains(t, detail, "can't be shown")
		assertNoSentinel(t, detail)
	})
}

func testMachinePlan(t *testing.T) *talosMachineResourceModel {
	t.Helper()

	bundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), config.TalosVersionCurrent)
	require.NoError(t, err)

	cc, err := generateClientConfigurationWithTTL(bundle, time.Hour)
	require.NoError(t, err)

	obj, diags := types.ObjectValueFrom(t.Context(), map[string]attr.Type{
		"ca_certificate":     types.StringType,
		"client_certificate": types.StringType,
		"client_key":         types.StringType,
	}, cc)
	require.False(t, diags.HasError())

	return &talosMachineResourceModel{
		Node:                types.StringValue("10.0.0.1"),
		Endpoint:            types.StringValue("10.0.0.1"),
		ClientConfiguration: obj,
		ShowConfigDiff:      types.BoolValue(true),
	}
}

func TestAddConfigDiffWarning(t *testing.T) {
	t.Parallel()

	plan := testMachinePlan(t)

	t.Run("shows the redacted diff of the live config", func(t *testing.T) {
		t.Parallel()

		var (
			diags    diag.Diagnostics
			gotNode  string
			fetchEnd string
		)

		fetch := func(_ context.Context, endpoint, node string, talosConfig *clientconfig.Config) ([]byte, error) {
			require.NotNil(t, talosConfig)

			fetchEnd, gotNode = endpoint, node

			return []byte(testMachineConfig("-LIVE", false)), nil
		}

		addConfigDiffWarning(t.Context(), &diags, plan, []byte(testMachineConfig("-PLANNED", true)), false, fetch)

		assert.Equal(t, "10.0.0.1", gotNode)
		assert.Equal(t, "10.0.0.1", fetchEnd)
		require.Len(t, diags, 1)
		assert.Equal(t, diag.SeverityWarning, diags[0].Severity())
		assert.Contains(t, diags[0].Summary(), "10.0.0.1")
		assert.Contains(t, diags[0].Detail(), "+        wipe: true")
		assertNoSentinel(t, diags[0].Summary()+diags[0].Detail())
	})

	t.Run("an unreachable node only warns, without any content", func(t *testing.T) {
		t.Parallel()

		var diags diag.Diagnostics

		fetch := func(context.Context, string, string, *clientconfig.Config) ([]byte, error) {
			return nil, errors.New("connection refused")
		}

		addConfigDiffWarning(t.Context(), &diags, plan, []byte(testMachineConfig("", true)), false, fetch)

		require.Len(t, diags, 1)
		assert.Equal(t, diag.SeverityWarning, diags[0].Severity())
		assert.Contains(t, diags[0].Summary(), "10.0.0.1")
		assert.Contains(t, diags[0].Detail(), "connection refused")
		assertNoSentinel(t, diags[0].Detail())
	})

	t.Run("nothing is fetched when the node or the client configuration is not known", func(t *testing.T) {
		t.Parallel()

		fetch := func(context.Context, string, string, *clientconfig.Config) ([]byte, error) {
			t.Error("fetched the live config")

			return nil, nil
		}

		unknownNode := *plan
		unknownNode.Node = types.StringUnknown()

		noClient := *plan
		noClient.ClientConfiguration = basetypes.NewObjectNull(plan.ClientConfiguration.AttributeTypes(t.Context()))

		for _, p := range []*talosMachineResourceModel{&unknownNode, &noClient} {
			var diags diag.Diagnostics

			addConfigDiffWarning(t.Context(), &diags, p, []byte(testMachineConfig("", true)), false, fetch)
			assert.Empty(t, diags)
		}
	})
}

func TestConfigDiffIgnoresK8sTags(t *testing.T) {
	t.Parallel()

	imported := func() *talosMachineResourceModel { // state right after an import: no hash, no image
		return &talosMachineResourceModel{MachineConfigurationHash: types.StringNull(), Image: types.StringNull()}
	}
	ignoring := &talosMachineResourceModel{IgnoreKubernetesUpgradeDrift: types.BoolValue(true)}

	// after an import, Update compares the planned hash with the active config, tags stripped: they are not applied
	assert.True(t, configDiffIgnoresK8sTags(imported(), ignoring))

	// without the flag, the tags are applied
	assert.False(t, configDiffIgnoresK8sTags(imported(), &talosMachineResourceModel{IgnoreKubernetesUpgradeDrift: types.BoolValue(false)}))

	// with a hash in the state (stale state, or the flag just enabled), Update compares with it: it differs here,
	// so the planned config is applied with its tags, and they must be shown
	stale := imported()
	stale.MachineConfigurationHash = types.StringValue("abc")
	stale.Image = types.StringValue("ghcr.io/siderolabs/installer:v1.15.0")
	assert.False(t, configDiffIgnoresK8sTags(stale, ignoring))
}
