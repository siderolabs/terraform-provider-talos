// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	frameworkpath "github.com/hashicorp/terraform-plugin-framework/path"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfversion"
	"github.com/siderolabs/talos/pkg/images"
	"github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/gendata"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"golang.org/x/mod/semver"

	"github.com/siderolabs/terraform-provider-talos/pkg/talos"
)

// TestAccTalosMachine_import verifies importing an existing node by address.
// Import only seeds id/node/endpoint; credentials and machine configuration come
// from HCL after import. A follow-up apply is not exercised here because Update
// contacts the node (unlike talos_machine_bootstrap's no-op Update).
func TestAccTalosMachine_import(t *testing.T) {
	resource.ParallelTest(t, resource.TestCase{
		IsUnitTest:               true, // import can be unit tested
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             testAccTalosMachineResourceConfigImport("10.5.0.2"),
				ResourceName:       "talos_machine.this",
				ImportStateId:      "10.5.0.2",
				ImportState:        true,
				ImportStatePersist: true,
				ImportStateCheck: func(is []*terraform.InstanceState) error {
					if len(is) != 1 {
						return fmt.Errorf("expected 1 state, got %d", len(is))
					}

					if is[0].ID != "10.5.0.2" {
						return fmt.Errorf("expected id %q, got %q", "10.5.0.2", is[0].ID)
					}

					if got := is[0].Attributes["node"]; got != "10.5.0.2" {
						return fmt.Errorf("expected node %q, got %q", "10.5.0.2", got)
					}

					if got := is[0].Attributes["endpoint"]; got != "10.5.0.2" {
						return fmt.Errorf("expected endpoint %q, got %q", "10.5.0.2", got)
					}

					return nil
				},
			},
		},
	})
}

// TestAccTalosMachine_bootstrap applies machine configuration via talos_machine,
// bootstraps etcd, waits for cluster health, and confirms idempotency.
func TestAccTalosMachine_bootstrap(t *testing.T) {
	baseImage := images.InstallerImageRepository("metal")

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	// the machine configuration active on the node before the show_config_diff step
	var liveBefore []byte

	resource.ParallelTest(t, resource.TestCase{
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccTalosMachineConfig(rName, baseImage, gendata.VersionTag, gendata.VersionTag),
				Check: resource.ComposeAggregateTestCheckFunc(
					testAccTalosMachineSaveLiveConfig("talos_machine.this", &liveBefore),
					resource.TestCheckResourceAttrSet("talos_machine.this", "id"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "node"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "image"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "machine_configuration_hash"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "client_configuration.ca_certificate"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "client_configuration.client_certificate"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "client_configuration.client_key"),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// second apply must produce an empty plan
			{
				Config:   testAccTalosMachineConfig(rName, baseImage, gendata.VersionTag, gendata.VersionTag),
				PlanOnly: true,
			},
			// show_config_diff with a config change: the plan builds the redacted diff against the
			// config active on the real node, and it must neither fail nor leak any secret of the node
			{
				Config: testAccTalosMachineConfigShowConfigDiff(rName, baseImage, gendata.VersionTag, gendata.VersionTag),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "show_config_diff", "true"),
					testAccCheckTalosMachineRedactedConfigDiff(t, "talos_machine.this", &liveBefore),
				),
			},
		},
	})
}

// testAccTalosMachineConfigShowConfigDiff is testAccTalosMachineConfig with show_config_diff enabled
// and a sysctl added to the machine configuration, which Talos applies without a reboot.
func testAccTalosMachineConfigShowConfigDiff(rName, imageUrl, imageTag, isoVersion string) string {
	cfg := testAccTalosMachineConfig(rName, imageUrl, imageTag, isoVersion)

	cfg = strings.Replace(cfg, "  config_patches = [\n",
		"  config_patches = [\n    yamlencode({ machine = { sysctls = { \"vm.max_map_count\" = \"262144\" } } }),\n", 1)
	cfg = strings.Replace(cfg, "  drain_on_upgrade = false\n",
		"  drain_on_upgrade = false\n  show_config_diff = true\n", 1)

	return cfg
}

// testAccTalosMachineLiveConfig reads the machine configuration active on the node of the resource.
func testAccTalosMachineLiveConfig(attrs map[string]string) ([]byte, error) {
	talosConfig, err := talos.TalosClientTFConfigToClientConfig(
		"test",
		attrs["client_configuration.ca_certificate"],
		attrs["client_configuration.client_certificate"],
		attrs["client_configuration.client_key"],
	)
	if err != nil {
		return nil, err
	}

	live, err := talos.TalosMachineLiveConfigBytes(context.Background(), attrs["endpoint"], attrs["node"], talosConfig)
	if err != nil {
		return nil, fmt.Errorf("reading the active machine configuration: %w", err)
	}

	return live, nil
}

// testAccTalosMachineSaveLiveConfig saves the machine configuration active on the node.
func testAccTalosMachineSaveLiveConfig(address string, dst *[]byte) resource.TestCheckFunc {
	return func(s *terraform.State) (err error) {
		*dst, err = testAccTalosMachineLiveConfig(s.RootModule().Resources[address].Primary.Attributes)

		return err
	}
}

// testAccCheckTalosMachineRedactedConfigDiff checks the redacted diff between the machine configuration which was
// active on the node before the change (liveBefore) and the planned one, like the plan warning does: it must show
// the change, be logged for the CI logs, and hold none of the secrets of the node.
func testAccCheckTalosMachineRedactedConfigDiff(t *testing.T, address string, liveBefore *[]byte) resource.TestCheckFunc {
	t.Helper()

	return func(s *terraform.State) error {
		attrs := s.RootModule().Resources[address].Primary.Attributes

		live, err := testAccTalosMachineLiveConfig(attrs)
		if err != nil {
			return err
		}

		diff, err := talos.RedactedConfigDiff(*liveBefore, []byte(attrs["machine_configuration"]))
		if err != nil {
			return fmt.Errorf("rendering the redacted diff: %w", err)
		}

		if len(*liveBefore) == 0 {
			return errors.New("the active machine configuration before the change was not saved")
		}

		t.Logf("redacted machine configuration diff (active before the change to planned):\n%s", diff)

		// a value which is not redacted
		if !strings.Contains(diff, "vm.max_map_count") {
			return fmt.Errorf("the diff does not show the added sysctl:\n%s", diff)
		}

		redacted, err := talos.RedactConfig(live)
		if err != nil {
			return fmt.Errorf("redacting the active machine configuration: %w", err)
		}

		if !strings.Contains(redacted, "REDACTED") {
			return errors.New("the redacted active machine configuration has no redacted value")
		}

		provider, err := configloader.NewFromBytes(live)
		if err != nil {
			return err
		}

		secrets := map[string]string{
			"machine token":   provider.Machine().Security().Token(),
			"bootstrap token": provider.Cluster().Token().Secret(),
		}

		// only one of them is set, depending on the Talos version contract
		for name, secret := range map[string]string{
			"AES-CBC encryption secret":   provider.Cluster().AESCBCEncryptionSecret(),
			"secretbox encryption secret": provider.Cluster().SecretboxEncryptionSecret(),
		} {
			if secret != "" {
				secrets[name] = secret
			}
		}

		if ca := provider.Machine().Security().IssuingCA(); ca != nil {
			secrets["machine CA key"] = base64.StdEncoding.EncodeToString(ca.Key)
		}

		for name, secret := range secrets {
			if secret == "" {
				return fmt.Errorf("no %s found in the active machine configuration", name)
			}

			if strings.Contains(redacted, secret) || strings.Contains(diff, secret) {
				return fmt.Errorf("the redacted configuration or diff leaks the %s", name)
			}
		}

		return nil
	}
}

// TestAccTalosMachine_bootstrapWithSchematic boots a vanilla ISO and leaves the
// initial install image at its default. Only talos_machine.image requests the
// non-default Factory schematic, exercising same-version reconciliation on Create.
//
// It also runs with drain_on_upgrade enabled and a kubeconfig, which is the situation of a
// control plane node whose Create upgrades it before etcd is bootstrapped, when there is no
// Kubernetes API server yet to drain through.
func TestAccTalosMachine_bootstrapWithSchematic(t *testing.T) {
	const (
		talosVersion = "v1.14.0"
		factoryImage = "factory.talos.dev/metal-installer/${talos_image_factory_schematic.this.id}"
	)

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	// Register the schematic with Factory before the node pulls its installer.
	config := testAccTalosMachineWithDrainBeforeBootstrap(t, testAccTalosMachineConfigWithoutInstallImage(rName, factoryImage, talosVersion, talosVersion)) + `
resource "talos_image_factory_schematic" "this" {
  schematic = yamlencode({
    customization = {
      extraKernelArgs = ["console=ttyS0"]
    }
  })
}
`

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_11_0), // kubeconfig_wo is write-only
		},
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					func(s *terraform.State) error {
						schematic, ok := s.RootModule().Resources["talos_image_factory_schematic.this"]
						if !ok || schematic.Primary == nil || schematic.Primary.ID == "" {
							return fmt.Errorf("factory schematic is missing from state")
						}

						if schematic.Primary.ID == images.DefaultInstallerImageSchematic {
							return fmt.Errorf("test schematic must differ from the initial installer schematic")
						}

						return checkNodeSchematic("talos_machine.this", schematic.Primary.ID)(s)
					},
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			{
				Config:   config,
				PlanOnly: true,
			},
		},
	})
}

// TestAccTalosMachine_drainWorkerUpgrade verifies that drain_on_upgrade = true works
// on worker nodes when kubeconfig_wo is provided. Workers do not serve the Talos
// kubeconfig API, so the provider must use the supplied kubeconfig to cordon and drain.
// Uses stable Talos releases so the LifecycleService path (pull → install → drain →
// reboot → uncordon) is exercised; the legacy path (< v1.13) silently skips drain.
//
// Both versions must be stable releases: Image Factory prunes pre-release installer
// images once the corresponding stable release ships, which silently breaks the
// install (node stays in maintenance mode) long after the test was written.
func TestAccTalosMachine_drainWorkerUpgrade(t *testing.T) {
	const (
		baseVersion    = "v1.13.9"
		upgradeVersion = "v1.14.0"
		// The worker boots the vanilla ISO but asks for a Factory schematic at the same
		// version, so Create itself upgrades it, with the drain enabled.
		schematicImage = "factory.talos.dev/metal-installer/${talos_image_factory_schematic.this.id}:" + baseVersion
	)

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_11_0),
		},
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Step 1: CP + worker, cluster bootstrapped and healthy. The worker is created
			// after the cluster exists and is upgraded to the Factory schematic by Create, so a
			// reboot against a real node happens on create, with a drain and an uncordon if the
			// kubelet has joined the cluster by then.
			{
				Config: testAccTalosMachineWorkerDrainConfig(rName, baseVersion, schematicImage),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("talos_machine.cp", "machine_configuration_hash"),
					resource.TestCheckResourceAttrSet("talos_machine.worker", "machine_configuration_hash"),
					func(s *terraform.State) error {
						schematic, ok := s.RootModule().Resources["talos_image_factory_schematic.this"]
						if !ok || schematic.Primary == nil || schematic.Primary.ID == "" {
							return fmt.Errorf("factory schematic is missing from state")
						}

						return checkNodeSchematic("talos_machine.worker", schematic.Primary.ID)(s)
					},
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// Step 2: upgrade the worker with drain_on_upgrade = true and a custom
			// drain_timeout. The worker must be drained via the Kubernetes API before
			// rebooting, and the configured timeout must round-trip into state.
			{
				Config: testAccTalosMachineWorkerDrainConfig(rName, baseVersion, images.InstallerImageRepository("metal")+":"+upgradeVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.worker", "image",
						images.InstallerImageRepository("metal")+":"+upgradeVersion),
					resource.TestCheckResourceAttr("talos_machine.worker", "drain_timeout", "3m"),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
		},
	})
}

// testAccTalosMachineWorkerDrainConfig creates a CP + worker cluster where the
// worker has drain_on_upgrade = true. cpImageTag is the Talos version for the CP;
// workerImage is the full target image reference for the worker (changed in step 2 to
// trigger an upgrade). It may refer to talos_image_factory_schematic.this.
func testAccTalosMachineWorkerDrainConfig(rName, cpImageTag, workerImage string) string {
	cpuMode := cpuModeDefault
	if os.Getenv("CI") != "" {
		cpuMode = cpuModeCI
	}

	// Both CP and worker boot from the same base ISO. The worker upgrade target
	// is controlled via talos_machine.image, not the ISO URL.
	isoURL := fmt.Sprintf(
		"https://github.com/siderolabs/talos/releases/download/%s/metal-amd64.iso",
		cpImageTag,
	)

	installerBase := images.InstallerImageRepository("metal")

	return fmt.Sprintf(`
resource "talos_machine_secrets" "this" {}

resource "talos_image_factory_schematic" "this" {
  schematic = yamlencode({
    customization = {
      extraKernelArgs = ["console=ttyS0"]
    }
  })
}

data "talos_machine_configuration" "cp" {
  cluster_name       = "test"
  cluster_endpoint   = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
  machine_type       = "controlplane"
  machine_secrets    = talos_machine_secrets.this.machine_secrets
  talos_version      = %[4]q
  kubernetes_version = "v1.35.3"
  docs               = false
  examples           = false
  config_patches = [
%[7]s
  ]
}

data "talos_machine_configuration" "worker" {
  cluster_name       = "test"
  cluster_endpoint   = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
  machine_type       = "worker"
  machine_secrets    = talos_machine_secrets.this.machine_secrets
  talos_version      = %[4]q
  kubernetes_version = "v1.35.3"
  docs               = false
  examples           = false
  config_patches = [
%[7]s
  ]
}

resource "libvirt_volume" "cp" {
  name = "%[1]s-cp"
  size = 6442450944
}

resource "libvirt_domain" "cp" {
  name     = "%[1]s-cp"
  firmware = "/usr/share/OVMF/OVMF_CODE_4M.fd"

  nvram {
    file     = "/var/lib/libvirt/qemu/nvram/%[1]s-cp_VARS.fd"
    template = "/usr/share/OVMF/OVMF_VARS_4M.fd"
  }

  lifecycle {
    ignore_changes = [cpu, nvram, disk["url"]]
  }

  cpu {
    mode = %[2]q
  }

  console {
    type        = "pty"
    target_port = "0"
  }

  graphics {
    type        = "vnc"
    listen_type = "address"
  }

  disk {
    url = %[3]q
  }

  disk {
    volume_id = libvirt_volume.cp.id
  }

  boot_device {
    dev = ["cdrom"]
  }

  network_interface {
    network_name   = "default"
    wait_for_lease = true
  }

  vcpu   = "2"
  memory = "4096"
}

resource "libvirt_volume" "worker" {
  name = "%[1]s-worker"
  size = 6442450944
}

resource "libvirt_domain" "worker" {
  name     = "%[1]s-worker"
  firmware = "/usr/share/OVMF/OVMF_CODE_4M.fd"

  nvram {
    file     = "/var/lib/libvirt/qemu/nvram/%[1]s-worker_VARS.fd"
    template = "/usr/share/OVMF/OVMF_VARS_4M.fd"
  }

  lifecycle {
    ignore_changes = [cpu, nvram, disk["url"]]
  }

  cpu { mode = %[2]q }

  console {
    type        = "pty"
    target_port = "0"
  }

  graphics {
    type        = "vnc"
    listen_type = "address"
  }

  disk {
    url = %[3]q
  }

  disk {
    volume_id = libvirt_volume.worker.id
  }

  boot_device {
    dev = ["cdrom"]
  }

  network_interface {
    network_name   = "default"
    wait_for_lease = true
  }

  vcpu   = "2"
  memory = "4096"
}

resource "talos_machine" "cp" {
  node                  = libvirt_domain.cp.network_interface[0].addresses[0]
  endpoint              = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration  = talos_machine_secrets.this.client_configuration
  machine_configuration = data.talos_machine_configuration.cp.machine_configuration
  image                 = "%[6]s:%[4]s"
  drain_on_upgrade      = false

  timeouts = {
    create = "20m"
    update = "60m"
    delete = "5m"
  }
}

resource "talos_machine_bootstrap" "this" {
  depends_on           = [talos_machine.cp]
  node                 = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration = talos_machine_secrets.this.client_configuration
}

ephemeral "talos_cluster_kubeconfig" "this" {
  machine_secrets = talos_machine_secrets.this.machine_secrets
  cluster_name    = "test"
  endpoint        = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
}

resource "talos_machine" "worker" {
  depends_on            = [talos_machine_bootstrap.this]
  node                  = libvirt_domain.worker.network_interface[0].addresses[0]
  endpoint              = libvirt_domain.worker.network_interface[0].addresses[0]
  client_configuration  = talos_machine_secrets.this.client_configuration
  machine_configuration = data.talos_machine_configuration.worker.machine_configuration
  image                 = %[5]q
  drain_on_upgrade      = true
  drain_timeout         = "3m"
  kubeconfig_wo         = ephemeral.talos_cluster_kubeconfig.this.kubeconfig_raw

  timeouts = {
    create = "20m"
    update = "60m"
    delete = "5m"
  }
}

data "talos_cluster_health" "this" {
  depends_on = [talos_machine.worker]

  client_configuration = talos_machine_secrets.this.client_configuration
  endpoints            = libvirt_domain.cp.network_interface[0].addresses
  control_plane_nodes  = libvirt_domain.cp.network_interface[0].addresses
  worker_nodes         = libvirt_domain.worker.network_interface[0].addresses

  timeouts = { read = "25m" }
}
`, rName, cpuMode, isoURL, cpImageTag, workerImage, installerBase,
		installDiskPatch(cpImageTag, fmt.Sprintf("%s:%s", installerBase, cpImageTag)))
}

// TestAccTalosMachine_upgrade tests that changing `image` triggers an OS upgrade:
// the node is initially at v1.12.7 and is upgraded to v1.13.0.
//
//nolint:dupl
func TestAccTalosMachine_upgrade(t *testing.T) {
	const (
		baseVersion    = "v1.12.7"
		upgradeVersion = "v1.13.0"
		// Same version as baseVersion, different schematic — see step 2.
		schematicImage = "factory.talos.dev/metal-installer/c9078f9419961640c712a8bf2bb9174933dfcf1da383fd8ea2b7dc21493f8bac"
		schematicID    = "c9078f9419961640c712a8bf2bb9174933dfcf1da383fd8ea2b7dc21493f8bac"
	)

	baseImage := images.InstallerImageRepository("metal")

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	resource.ParallelTest(t, resource.TestCase{
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Step 1: node at base version, cluster bootstrapped and healthy
			{
				Config: testAccTalosMachineConfig(rName, baseImage, baseVersion, baseVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("%s:%s", baseImage, baseVersion)),
					resource.TestCheckResourceAttrSet("talos_machine.this", "machine_configuration_hash"),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// Step 2: change only the schematic, staying on baseVersion (issue #377).
			// The node is pre-1.13 here, so talosMachineUpgrade falls back to
			// talosMachineUpgradeLegacy, whose completion check used to compare only the
			// image tag and so reported success without upgrading anything.
			// TestAccTalosMachine_upgradeSchematic covers the same change on v1.13+, which
			// takes the LifecycleService path instead.
			//
			// Asserted against the node rather than state: when the upgrade is skipped
			// Terraform still records the new image, so an attribute check (and the
			// PlanOnly step below) passes either way.
			{
				Config: testAccTalosMachineConfig(rName, schematicImage, baseVersion, baseVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("%s:%s", schematicImage, baseVersion)),
					checkNodeSchematic("talos_machine.this", schematicID),
				),
			},
			// Step 3: upgrade to v1.13.0, cluster still healthy afterwards
			{
				Config: testAccTalosMachineConfig(rName, baseImage, upgradeVersion, baseVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("%s:%s", baseImage, upgradeVersion)),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// Step 4: idempotency after upgrade
			{
				Config:   testAccTalosMachineConfig(rName, baseImage, upgradeVersion, baseVersion),
				PlanOnly: true,
			},
		},
	})
}

// TestAccTalosMachine_upgrade tests that changing image schematic triggers an OS upgrade.
// It will use the same version v1.13.0 before and after upgrade.
//
//nolint:dupl
func TestAccTalosMachine_upgradeSchematic(t *testing.T) {
	const (
		talosVersion = "v1.13.0"
		upgradeImage = "factory.talos.dev/metal-installer/c9078f9419961640c712a8bf2bb9174933dfcf1da383fd8ea2b7dc21493f8bac"
	)

	baseImage := images.InstallerImageRepository("metal")

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	resource.ParallelTest(t, resource.TestCase{
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Step 1: node at base version, cluster bootstrapped and healthy
			{
				Config: testAccTalosMachineConfig(rName, baseImage, talosVersion, talosVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("%s:%s", baseImage, talosVersion)),
					resource.TestCheckResourceAttrSet("talos_machine.this", "machine_configuration_hash"),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// Step 2: change the image schematic, cluster still healthy afterwards
			{
				Config: testAccTalosMachineConfig(rName, upgradeImage, talosVersion, talosVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("%s:%s", upgradeImage, talosVersion)),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// Step 3: idempotency after upgrade
			{
				Config:   testAccTalosMachineConfig(rName, upgradeImage, talosVersion, talosVersion),
				PlanOnly: true,
			},
		},
	})
}

// TestAccTalosMachine_upgradeDoesNotApplyK8sImages proves that talos_machine never
// applies the five K8s component image fields in two distinct scenarios:
//
//   - Step 2: Talos image and kubernetes_version both change simultaneously
//     (imageChanged path). The OS upgrade proceeds; K8s image fields are not applied.
//   - Step 3: Only kubernetes_version changes (no OS upgrade). K8s image fields are
//     not applied.
//
// talos_version and machine.install.image stay constant throughout so the only diffs
// in the generated machine configuration are the five K8s image fields.
// machine_configuration_hash must equal the step-1 value in both steps.
func TestAccTalosMachine_upgradeDoesNotApplyK8sImages(t *testing.T) {
	const (
		// isoVersion is the ISO used to boot the VM and the talos_version contract
		// baked into the machine configuration. It stays constant across all steps
		// so only the Talos installer image (talos_machine.image) and kubernetes_version
		// change — isolating the K8s image ownership boundary.
		isoVersion     = "v1.12.7"
		upgradeVersion = "v1.13.0"
		baseK8s        = "v1.35.3"
		step2K8s       = "v1.35.4" // bumped simultaneously with OS upgrade in step 2
		step3K8s       = "v1.36.0" // bumped alone (no OS change) in step 3
	)

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	var step1Hash string

	hashUnchanged := func(v string) error {
		if v != step1Hash {
			return fmt.Errorf(
				"machine_configuration_hash changed from %q to %q: talos_machine applied K8s image fields that should be owned by talos_cluster/upgrade-k8s",
				step1Hash, v,
			)
		}

		return nil
	}

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_11_0),
		},
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Step 1: bootstrap at isoVersion with baseK8s; capture hash.
			{
				Config: testAccTalosMachineConfigUpgradeAndK8sBump(rName, isoVersion, isoVersion, baseK8s, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("talos_machine.this", "machine_configuration_hash"),
					resource.TestCheckResourceAttrWith("talos_machine.this", "machine_configuration_hash", func(v string) error {
						step1Hash = v

						return nil
					}),
				),
			},
			// Step 2: upgrade Talos image to upgradeVersion AND bump kubernetes_version
			// simultaneously (imageChanged path). talos_version and machine.install.image
			// stay constant, so the config diff is only the five K8s image fields.
			// The OS upgrade must proceed; K8s image fields must NOT be applied.
			{
				Config: testAccTalosMachineConfigUpgradeAndK8sBump(rName, isoVersion, upgradeVersion, step2K8s, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("ghcr.io/siderolabs/installer:%s", upgradeVersion)),
					resource.TestCheckResourceAttrWith("talos_machine.this", "machine_configuration_hash", hashUnchanged),
				),
			},
			// Step 3: bump kubernetes_version only (OS stays at upgradeVersion).
			// K8s image fields must NOT be applied — hash must remain step-1 value.
			{
				Config: testAccTalosMachineConfigUpgradeAndK8sBump(rName, isoVersion, upgradeVersion, step3K8s, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrWith("talos_machine.this", "machine_configuration_hash", hashUnchanged),
				),
			},
		},
	})
}

// TestAccTalosMachine_multidocK8sImagesOwned verifies that bumping kubernetes_version
// does NOT change machine_configuration_hash when Talos 1.14+ emits multi-document YAML
// (KubeControllerManagerConfig and KubeSchedulerConfig as separate documents). The image
// fields in those documents are upgrade-k8s-managed and must be stripped before hashing,
// just like the five v1alpha1 image paths on older Talos versions.
func TestAccTalosMachine_multidocK8sImagesOwned(t *testing.T) {
	var (
		// talosVersion tracks the current dep so the booted node matches the
		// config documents generated by this version of the machinery package.
		// Hardcoding an older alpha risks "document type not registered" errors
		// when the machinery generates doc kinds unknown to that older node.
		talosVersion = gendata.VersionTag
		baseK8s      = "v1.36.0"
		bumpedK8s    = "v1.36.1"
	)

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	var step1Hash string

	hashUnchanged := func(v string) error {
		if v != step1Hash {
			return fmt.Errorf(
				"machine_configuration_hash changed from %q to %q: talos_machine applied multi-doc K8s image fields that should be owned by talos_cluster/upgrade-k8s",
				step1Hash, v,
			)
		}

		return nil
	}

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_11_0),
		},
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Step 1: boot at the dep version with k8s 1.36.0; apply multi-doc config.
			// talosVersion (= gendata.VersionTag) causes talos_machine_configuration
			// to emit multi-doc YAML (KubeControllerManagerConfig and KubeSchedulerConfig
			// as separate documents). Capture the stripped hash.
			// Bootstrap is intentionally omitted: we only need the machine config applied
			// (not a running cluster) to verify hash stability.
			{
				Config: testAccTalosMachineConfigK8sBumpNoBootstrap(rName, talosVersion, baseK8s, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("talos_machine.this", "machine_configuration_hash"),
					resource.TestCheckResourceAttrWith("talos_machine.this", "machine_configuration_hash", func(v string) error {
						step1Hash = v

						return nil
					}),
				),
			},
			// Step 2: bump kubernetes_version from 1.36.0 to 1.36.1 (Talos version contract unchanged).
			// In multi-doc format the controller-manager and scheduler image fields live in
			// KubeControllerManagerConfig / KubeSchedulerConfig documents; stripK8sImages
			// strips the image tag from those documents via k8sDocImageKinds, so the hash
			// must remain equal to the step-1 value.
			{
				Config: testAccTalosMachineConfigK8sBumpNoBootstrap(rName, talosVersion, bumpedK8s, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrWith("talos_machine.this", "machine_configuration_hash", hashUnchanged),
				),
			},
			// Step 3: idempotency — plan must be empty after the k8s bump.
			{
				Config:   testAccTalosMachineConfigK8sBumpNoBootstrap(rName, talosVersion, bumpedK8s, true),
				PlanOnly: true,
			},
		},
	})
}

// TestAccTalosMachine_upgradeLifecycle tests the LifecycleService upgrade path (Talos ≥ v1.13):
// the node boots at v1.14.0 and is upgraded via ImageClient.Pull + LifecycleService.Upgrade.
//
// Base version is the prior stable minor's latest patch: Image Factory prunes pre-release
// installer images once the corresponding stable release ships, and older minors may
// eventually lose assets, so pin to versions still served at the time of writing.
//
//nolint:dupl
func TestAccTalosMachine_upgradeLifecycle(t *testing.T) {
	const (
		baseVersion    = "v1.13.9"
		upgradeVersion = "v1.14.0"
	)

	baseImage := images.InstallerImageRepository("metal")

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	resource.ParallelTest(t, resource.TestCase{
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Step 1: node at v1.13.9, cluster bootstrapped and healthy
			{
				Config: testAccTalosMachineConfig(rName, baseImage, baseVersion, baseVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("%s:%s", baseImage, baseVersion)),
					resource.TestCheckResourceAttrSet("talos_machine.this", "machine_configuration_hash"),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// Step 2: upgrade to v1.14.0 via LifecycleService (new path), cluster still healthy
			{
				Config: testAccTalosMachineConfig(rName, baseImage, upgradeVersion, baseVersion),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("talos_machine.this", "image",
						fmt.Sprintf("%s:%s", baseImage, upgradeVersion)),
					resource.TestCheckResourceAttrSet("data.talos_cluster_health.this", "id"),
				),
			},
			// Step 3: idempotency after upgrade
			{
				Config:   testAccTalosMachineConfig(rName, baseImage, upgradeVersion, baseVersion),
				PlanOnly: true,
			},
		},
	})
}

// TestAccTalosMachine_bootstrapWithWriteOnlyClientConfig verifies that talos_machine
// creates successfully when client_configuration_wo is used instead of client_configuration,
// and that client_configuration is absent from state after apply.
// Without the fix in Create(), OpenTofu would reject the apply with
// "provider produced inconsistent result after apply" because the plan said
// client_configuration = null but the provider returned a non-null value.
func TestAccTalosMachine_bootstrapWithWriteOnlyClientConfig(t *testing.T) {
	baseImage := images.InstallerImageRepository("metal")

	rName := acctest.RandStringFromCharSet(10, acctest.CharSetAlpha)

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_11_0),
		},
		ExternalProviders: map[string]resource.ExternalProvider{
			"libvirt": {
				Source:            "dmacvicar/libvirt",
				VersionConstraint: "= 0.8.3",
			},
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccTalosMachineConfigWithWriteOnlyAttrs(rName, baseImage, gendata.VersionTag, gendata.VersionTag),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("talos_machine.this", "id"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "node"),
					resource.TestCheckResourceAttrSet("talos_machine.this", "machine_configuration_hash"),
					// write-only variants used — client_configuration must be absent from state
					resource.TestCheckNoResourceAttr("talos_machine.this", "client_configuration.ca_certificate"),
					resource.TestCheckNoResourceAttr("talos_machine.this", "client_configuration.client_certificate"),
					resource.TestCheckNoResourceAttr("talos_machine.this", "client_configuration.client_key"),
					// machine_configuration_wo used — machine_configuration must be absent from state
					resource.TestCheckNoResourceAttr("talos_machine.this", "machine_configuration"),
				),
				// Ephemeral secrets regenerate on each Open, so the machine_configuration_hash
				// will differ on the next plan — expected drift for this anti-pattern.
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// TestUpdate_ClientConfigWO_RemainsNullInState is a red-phase test for issue #355.
// It proves that Update() unconditionally sets plan.ClientConfiguration (the non-write-only
// variant) even when client_configuration_wo was used, causing Terraform to reject the
// apply with "inconsistent values for sensitive attribute".
//
// The test bypasses network calls by setting image and machine_configuration_hash to the
// same values in plan and state — both imageChanged and configChanged are false, so the
// provider writes state directly without any RPC. After the fix the test passes; without
// the fix it fails because client_configuration is non-null in the returned state.
func TestUpdate_ClientConfigWO_RemainsNullInState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := talos.NewTalosMachineResource()

	var schemaResp frameworkresource.SchemaResponse

	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)

	sch := schemaResp.Schema

	schTFType, ok := sch.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("schema TerraformType is not tftypes.Object")
	}

	nullVals := func() map[string]tftypes.Value {
		m := make(map[string]tftypes.Value, len(schTFType.AttributeTypes))
		for name, typ := range schTFType.AttributeTypes {
			m[name] = tftypes.NewValue(typ, nil)
		}

		return m
	}

	// talosClientTFConfigToTalosClientConfig only base64-decodes and stores bytes;
	// any valid base64 string is accepted without certificate validation.
	fakeB64 := base64.StdEncoding.EncodeToString([]byte("fake-cred"))

	ccWOTFType, ok := schTFType.AttributeTypes["client_configuration_wo"].(tftypes.Object)
	if !ok {
		t.Fatal("client_configuration_wo is not tftypes.Object in schema")
	}

	ccWOVal := tftypes.NewValue(ccWOTFType, map[string]tftypes.Value{
		"ca_certificate":     tftypes.NewValue(tftypes.String, fakeB64),
		"client_certificate": tftypes.NewValue(tftypes.String, fakeB64),
		"client_key":         tftypes.NewValue(tftypes.String, fakeB64),
	})

	const image = "ghcr.io/siderolabs/installer:v1.12.0"

	sum := sha256.Sum256([]byte("machine: {}"))
	hash := hex.EncodeToString(sum[:])

	// State from a previous Create that used client_configuration_wo:
	// client_configuration is null, image and hash are known.
	sv := nullVals()
	sv["id"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	sv["node"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	sv["endpoint"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	sv["image"] = tftypes.NewValue(tftypes.String, image)
	sv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, hash)
	stateRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, sv)

	// Plan: identical image and hash so imageChanged=false and configChanged=false,
	// meaning Update() makes no network calls and proceeds directly to state.Set.
	// Write-only attrs are null in the plan — Terraform passes them via Config only.
	pv := nullVals()
	pv["id"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	pv["node"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	pv["endpoint"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	pv["image"] = tftypes.NewValue(tftypes.String, image)
	pv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, hash)
	planRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, pv)

	// Config carries the write-only credentials that the plan does not expose.
	cv := nullVals()
	cv["id"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	cv["node"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	cv["endpoint"] = tftypes.NewValue(tftypes.String, "10.0.0.1")
	cv["image"] = tftypes.NewValue(tftypes.String, image)
	cv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, hash)
	cv["client_configuration_wo"] = ccWOVal
	configRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, cv)

	planObj := tfsdk.Plan{Schema: sch, Raw: planRaw}
	stateObj := tfsdk.State{Schema: sch, Raw: stateRaw}
	configObj := tfsdk.Config{Schema: sch, Raw: configRaw}

	req := frameworkresource.UpdateRequest{
		Plan:   planObj,
		State:  stateObj,
		Config: configObj,
	}
	resp := frameworkresource.UpdateResponse{State: tfsdk.State{Schema: sch, Raw: stateRaw}}

	r.Update(ctx, req, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("Update() returned unexpected diagnostics: %v", resp.Diagnostics)
	}

	var cc basetypes.ObjectValue
	if diags := resp.State.GetAttribute(ctx, frameworkpath.Root("client_configuration"), &cc); diags.HasError() {
		t.Fatalf("GetAttribute(client_configuration): %v", diags)
	}

	if !cc.IsNull() {
		t.Error("client_configuration must remain null in state when client_configuration_wo is used; Update leaked credentials into state (issue #355)")
	}
}

// testAccTalosMachineConfig generates HCL for a talos_machine resource backed by a
// libvirt VM, with etcd bootstrap and cluster health check always included.
// imageTag is the desired Talos installer image version.
// isoVersion is the Talos version of the ISO used to boot the libvirt VM.
const (
	cpuModeDefault = "host-passthrough"
	cpuModeCI      = "host-model"
)

// installDiskPatch renders a config_patches entry selecting the install disk, in the form
// the target Talos version accepts.
//
// Talos 1.14 moved the install settings into an UnattendedInstallConfig document.
// .machine.install still works there — it is deprecated but still validated for backwards
// compatibility — but the two forms cannot be combined: UnattendedInstallConfig's
// V1Alpha1ConflictValidate rejects a config that also carries .machine.install
// ("UnattendedInstallConfig config is incompatible with v1alpha1 config"). Pre-1.14
// machinery does not register the document kind at all.
//
// The generated config for a 1.14 contract already contains an UnattendedInstallConfig,
// so the patch must use the document form there and the legacy form on older versions.
//
// Every libvirt fixture below boots a single virtio disk, so the device path is fixed.
// image is optional; when empty the installer image is left as generated.
func installDiskPatch(talosVersion, image string) string {
	const devPath = "/dev/vda"

	if semver.Compare(semver.MajorMinor(talosVersion), "v1.14") < 0 {
		install := fmt.Sprintf("          disk = %q\n", devPath)
		if image != "" {
			install = fmt.Sprintf("          disk  = %q\n          image = %q\n", devPath, image)
		}

		return "    yamlencode({\n      machine = {\n        install = {\n" + install + "        }\n      }\n    })"
	}

	installer := ""
	if image != "" {
		installer = fmt.Sprintf("      installer = {\n        image = %q\n      }\n", image)
	}

	return "    yamlencode({\n" +
		"      apiVersion = \"v1alpha1\"\n" +
		"      kind       = \"UnattendedInstallConfig\"\n" +
		installer +
		"      provisioning = {\n" +
		"        diskSelector = {\n" +
		fmt.Sprintf("          match = %q\n", "disk.dev_path == '"+devPath+"'") +
		"        }\n      }\n    })"
}

func testAccTalosMachineResourceConfigImport(node string) string {
	return fmt.Sprintf(`
resource "talos_machine_secrets" "this" {}

data "talos_machine_configuration" "this" {
  cluster_name     = "example-cluster"
  machine_type     = "controlplane"
  cluster_endpoint = "https://%s:6443"
  machine_secrets  = talos_machine_secrets.this.machine_secrets
  docs             = false
  examples         = false
}

resource "talos_machine" "this" {
  node                  = "%s"
  client_configuration  = talos_machine_secrets.this.client_configuration
  machine_configuration = data.talos_machine_configuration.this.machine_configuration
}
`, node, node)
}

// testAccTalosMachineWithDrainBeforeBootstrap enables drain_on_upgrade on the machine and
// gives it a kubeconfig generated from the secrets, which exists before the cluster does.
func testAccTalosMachineWithDrainBeforeBootstrap(t *testing.T, config string) string {
	t.Helper()

	const drainOff = "  drain_on_upgrade = false\n"

	if !strings.Contains(config, drainOff) {
		t.Fatal("the machine config has no drain_on_upgrade = false to turn on")
	}

	config = strings.Replace(config, drainOff,
		"  drain_on_upgrade = true\n  kubeconfig_wo    = ephemeral.talos_cluster_kubeconfig.drain.kubeconfig_raw\n", 1)

	return config + `
ephemeral "talos_cluster_kubeconfig" "drain" {
  machine_secrets = talos_machine_secrets.this.machine_secrets
  cluster_name    = "test"
  endpoint        = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
}
`
}

func testAccTalosMachineConfig(rName, imageUrl, imageTag, isoVersion string) string {
	return testAccTalosMachineConfigWithInstallImage(rName, imageUrl, imageTag, isoVersion, true)
}

func testAccTalosMachineConfigWithoutInstallImage(rName, imageUrl, imageTag, isoVersion string) string {
	return testAccTalosMachineConfigWithInstallImage(rName, imageUrl, imageTag, isoVersion, false)
}

func testAccTalosMachineConfigWithInstallImage(rName, imageUrl, imageTag, isoVersion string, includeInstallImage bool) string {
	cpuMode := cpuModeDefault
	if os.Getenv("CI") != "" {
		cpuMode = cpuModeCI
	}

	isoURL := fmt.Sprintf(
		"https://github.com/siderolabs/talos/releases/download/%s/metal-amd64.iso",
		isoVersion,
	)

	configPatch := installDiskPatch(imageTag, "")
	if includeInstallImage {
		configPatch = installDiskPatch(imageTag, fmt.Sprintf("%s:%s", imageUrl, isoVersion))
	}

	return fmt.Sprintf(`
resource "talos_machine_secrets" "this" {}

data "talos_machine_configuration" "this" {
  cluster_name       = "test"
  cluster_endpoint   = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
  machine_type       = "controlplane"
  machine_secrets    = talos_machine_secrets.this.machine_secrets
  talos_version      = %[5]q
  kubernetes_version = "v1.35.3"
  docs               = false
  examples           = false
  config_patches = [
%[7]s
  ]
}

resource "libvirt_volume" "cp" {
  name = %[1]q
  size = 6442450944
}

resource "libvirt_domain" "cp" {
  name     = %[1]q
  firmware = "/usr/share/OVMF/OVMF_CODE_4M.fd"

  nvram {
    file     = "/var/lib/libvirt/qemu/nvram/%[1]s_VARS.fd"
    template = "/usr/share/OVMF/OVMF_VARS_4M.fd"
  }

  lifecycle {
    ignore_changes = [cpu, nvram, disk["url"]]
  }

  cpu {
    mode = %[2]q
  }

  console {
    type        = "pty"
    target_port = "0"
  }

  graphics {
    type        = "vnc"
    listen_type = "address"
  }

  disk {
    url = %[3]q
  }

  disk {
    volume_id = libvirt_volume.cp.id
  }

  boot_device {
    dev = ["cdrom"]
  }

  network_interface {
    network_name   = "default"
    wait_for_lease = true
  }

  vcpu   = "2"
  memory = "4096"
}

resource "talos_machine" "this" {
  node                  = libvirt_domain.cp.network_interface[0].addresses[0]
  endpoint              = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration  = talos_machine_secrets.this.client_configuration
  machine_configuration = data.talos_machine_configuration.this.machine_configuration
  image            = "%[4]s:%[5]s"
  drain_on_upgrade = false

  timeouts = {
    create = "20m"
    update = "60m"
    delete = "5m"
  }
}

resource "talos_machine_bootstrap" "this" {
  depends_on           = [talos_machine.this]
  node                 = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration = talos_machine_secrets.this.client_configuration
}

resource "talos_cluster_kubeconfig" "this" {
  depends_on           = [talos_machine_bootstrap.this]
  client_configuration = talos_machine_secrets.this.client_configuration
  node                 = libvirt_domain.cp.network_interface[0].addresses[0]
}

data "talos_cluster_health" "this" {
  depends_on = [talos_cluster_kubeconfig.this]

  client_configuration = talos_machine_secrets.this.client_configuration
  endpoints            = libvirt_domain.cp.network_interface[0].addresses
  control_plane_nodes  = libvirt_domain.cp.network_interface[0].addresses

  timeouts = {
    read = "25m"
  }
}
`, rName, cpuMode, isoURL, imageUrl, imageTag, isoVersion, configPatch)
}

// testAccTalosMachineConfigWithWriteOnlyAttrs uses ephemeral talos_machine_secrets and
// talos_machine_configuration so that no credentials touch state, exercising the
// client_configuration_wo / machine_configuration_wo code path end-to-end.
func testAccTalosMachineConfigWithWriteOnlyAttrs(rName, imageUrl, imageTag, isoVersion string) string {
	cpuMode := cpuModeDefault
	if os.Getenv("CI") != "" {
		cpuMode = cpuModeCI
	}

	isoURL := fmt.Sprintf(
		"https://github.com/siderolabs/talos/releases/download/%s/metal-amd64.iso",
		isoVersion,
	)

	return fmt.Sprintf(`
ephemeral "talos_machine_secrets" "this" {}

ephemeral "talos_machine_configuration" "this" {
  cluster_name       = "test"
  cluster_endpoint   = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
  machine_type       = "controlplane"
  machine_secrets    = ephemeral.talos_machine_secrets.this.machine_secrets
  talos_version      = %[5]q
  kubernetes_version = "v1.35.3"
  docs               = false
  examples           = false
  config_patches = [
%[7]s
  ]
}

resource "libvirt_volume" "cp" {
  name = %[1]q
  size = 6442450944
}

resource "libvirt_domain" "cp" {
  name     = %[1]q
  firmware = "/usr/share/OVMF/OVMF_CODE_4M.fd"

  nvram {
    file     = "/var/lib/libvirt/qemu/nvram/%[1]s_VARS.fd"
    template = "/usr/share/OVMF/OVMF_VARS_4M.fd"
  }

  lifecycle {
    ignore_changes = [cpu, nvram, disk["url"]]
  }

  cpu {
    mode = %[2]q
  }

  console {
    type        = "pty"
    target_port = "0"
  }

  graphics {
    type        = "vnc"
    listen_type = "address"
  }

  disk {
    url = %[3]q
  }

  disk {
    volume_id = libvirt_volume.cp.id
  }

  boot_device {
    dev = ["cdrom"]
  }

  network_interface {
    network_name   = "default"
    wait_for_lease = true
  }

  vcpu   = "2"
  memory = "4096"
}

resource "talos_machine" "this" {
  node                     = libvirt_domain.cp.network_interface[0].addresses[0]
  endpoint                 = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration_wo  = ephemeral.talos_machine_secrets.this.client_configuration
  machine_configuration_wo = ephemeral.talos_machine_configuration.this.machine_configuration
  image            = "%[4]s:%[5]s"
  drain_on_upgrade = false

  timeouts = {
    create = "20m"
    update = "60m"
    delete = "5m"
  }
}
`, rName, cpuMode, isoURL, imageUrl, imageTag, isoVersion,
		installDiskPatch(imageTag, fmt.Sprintf("%s:%s", imageUrl, isoVersion)))
}

// TestValidateConfig_DrainKubeconfigRequirement verifies that ValidateConfig rejects
// configs where drain_on_upgrade is enabled (explicitly or by default), image is managed,
// and no kubeconfig is supplied. Drain only runs during OS upgrades (when image is set),
// so configs without image must not require kubeconfig.
//
// Regression: drain_on_upgrade defaults to true, so omitting it (null in config, before
// defaults are applied) must also trigger the error — not silently pass.
func TestValidateConfig_DrainKubeconfigRequirement(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := talos.NewTalosMachineResource()

	var schemaResp frameworkresource.SchemaResponse

	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)

	sch := schemaResp.Schema

	schTFType, ok := sch.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("schema TerraformType is not tftypes.Object")
	}

	clientConfigAttrType, ok := schTFType.AttributeTypes["client_configuration"].(tftypes.Object)
	if !ok {
		t.Fatal("client_configuration attribute type is not tftypes.Object")
	}

	clientConfigVal := tftypes.NewValue(clientConfigAttrType, map[string]tftypes.Value{
		"ca_certificate":     tftypes.NewValue(tftypes.String, "ca"),
		"client_certificate": tftypes.NewValue(tftypes.String, "cert"),
		"client_key":         tftypes.NewValue(tftypes.String, "key"),
	})

	nullVals := func() map[string]tftypes.Value {
		m := make(map[string]tftypes.Value, len(schTFType.AttributeTypes))
		for name, typ := range schTFType.AttributeTypes {
			m[name] = tftypes.NewValue(typ, nil)
		}

		return m
	}

	boolVal := func(b bool) tftypes.Value { return tftypes.NewValue(tftypes.Bool, b) }
	boolValPtr := func(b bool) *tftypes.Value {
		v := boolVal(b)

		return &v
	}

	strPtr := func(s string) *string { return &s }

	const imageRef = "ghcr.io/siderolabs/installer:v1.13.0"

	tests := []struct {
		drainOnUpgrade      *tftypes.Value // nil = omitted (null) in config
		kubeconfig          *string        // nil = null; &"" = empty string; &"x" = value
		kubeconfigWO        *string        // nil = null; &"" = empty string; &"x" = value
		name                string
		imageSet            bool // true = set image to imageRef
		kubeconfigWOUnknown bool // true = kubeconfig_wo is an unresolved reference (unknown)
		wantError           bool
	}{
		{
			name:           "image set, drain=true explicit, no kubeconfig",
			imageSet:       true,
			drainOnUpgrade: boolValPtr(true),
			wantError:      true,
		},
		{
			name:           "image set, drain omitted (defaults to true), no kubeconfig",
			imageSet:       true,
			drainOnUpgrade: nil,
			wantError:      true,
		},
		{
			name:           "image set, drain=true, kubeconfig empty string",
			imageSet:       true,
			drainOnUpgrade: boolValPtr(true),
			kubeconfig:     strPtr(""),
			wantError:      true,
		},
		{
			name:           "image set, drain=true, kubeconfig whitespace",
			imageSet:       true,
			drainOnUpgrade: boolValPtr(true),
			kubeconfig:     strPtr("   "),
			wantError:      true,
		},
		{
			name:           "image set, drain=false, no kubeconfig",
			imageSet:       true,
			drainOnUpgrade: boolValPtr(false),
			wantError:      false,
		},
		{
			name:           "image set, drain=true, kubeconfig set",
			imageSet:       true,
			drainOnUpgrade: boolValPtr(true),
			kubeconfig:     strPtr("kubeconfig-yaml-content"),
			wantError:      false,
		},
		{
			name:           "image set, drain=true, kubeconfig_wo set",
			imageSet:       true,
			drainOnUpgrade: boolValPtr(true),
			kubeconfigWO:   strPtr("kubeconfig-yaml-content"),
			wantError:      false,
		},
		{
			name:           "no image (config-only), drain=true, no kubeconfig",
			imageSet:       false,
			drainOnUpgrade: boolValPtr(true),
			wantError:      false,
		},
		{
			name:                "image set, drain=true, kubeconfig_wo unknown (ephemeral ref not yet resolved)",
			imageSet:            true,
			drainOnUpgrade:      boolValPtr(true),
			kubeconfigWOUnknown: true,
			wantError:           false,
		},
	}

	rvc, ok := r.(frameworkresource.ResourceWithValidateConfig)
	if !ok {
		t.Fatal("resource does not implement ResourceWithValidateConfig")
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			vals := nullVals()
			vals["client_configuration"] = clientConfigVal
			vals["machine_configuration"] = tftypes.NewValue(tftypes.String, "config: {}")

			if tc.imageSet {
				vals["image"] = tftypes.NewValue(tftypes.String, imageRef)
			}

			if tc.drainOnUpgrade == nil {
				vals["drain_on_upgrade"] = tftypes.NewValue(tftypes.Bool, nil)
			} else {
				vals["drain_on_upgrade"] = *tc.drainOnUpgrade
			}

			if tc.kubeconfig != nil {
				vals["kubeconfig"] = tftypes.NewValue(tftypes.String, *tc.kubeconfig)
			}

			if tc.kubeconfigWOUnknown {
				vals["kubeconfig_wo"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
			} else if tc.kubeconfigWO != nil {
				vals["kubeconfig_wo"] = tftypes.NewValue(tftypes.String, *tc.kubeconfigWO)
			}

			raw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, vals)
			req := frameworkresource.ValidateConfigRequest{
				Config: tfsdk.Config{Schema: sch, Raw: raw},
			}
			resp := frameworkresource.ValidateConfigResponse{}

			rvc.ValidateConfig(ctx, req, &resp)

			if tc.wantError && !resp.Diagnostics.HasError() {
				t.Error("expected validation error, got none")
			}

			if !tc.wantError && resp.Diagnostics.HasError() {
				t.Errorf("unexpected validation error: %v", resp.Diagnostics)
			}
		})
	}
}

// TestImageHasUseStateForUnknown verifies that `image` carries UseStateForUnknown.
// The Terraform framework resolves Unknown → prior-state value before Create or
// Update is called, so the bare IsNull() guard in both methods is correct and a
// defensive IsUnknown() check is unnecessary.
func TestImageHasUseStateForUnknown(t *testing.T) {
	t.Parallel()

	r := talos.NewTalosMachineResource()

	var resp frameworkresource.SchemaResponse

	r.Schema(context.Background(), frameworkresource.SchemaRequest{}, &resp)

	imageAttr, ok := resp.Schema.Attributes["image"].(schema.StringAttribute)
	if !ok {
		t.Fatal("image attribute not found or wrong type")
	}

	// A non-empty PlanModifiers slice means UseStateForUnknown (or similar) is
	// registered; the framework guarantees the value is Known before CRUD methods run.
	if len(imageAttr.PlanModifiers) == 0 {
		t.Fatal("image has no plan modifier — Unknown can reach Create/Update")
	}
}

// TestModifyPlan_UnchangedConfig_HashIsKnown calls the real ModifyPlan and
// verifies that when the planned config bytes produce the same hash as the one
// already stored in state, the planned machine_configuration_hash is set to the
// known state value — so Update() correctly skips re-applying unchanged config.
func TestModifyPlan_UnchangedConfig_HashIsKnown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := talos.NewTalosMachineResource()

	var schemaResp frameworkresource.SchemaResponse

	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)

	sch := schemaResp.Schema

	cfgContent := "machine: {}"
	cfgBytes := []byte(cfgContent)
	expectedHash, _ := talos.K8sManagedConfigHash(cfgBytes)

	// Build tftypes.Value with null for every attribute, then override the ones
	// ModifyPlan actually reads.
	schTFType, ok := sch.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("schema TerraformType is not tftypes.Object")
	}

	nullVals := func() map[string]tftypes.Value {
		m := make(map[string]tftypes.Value, len(schTFType.AttributeTypes))
		for name, typ := range schTFType.AttributeTypes {
			m[name] = tftypes.NewValue(typ, nil)
		}

		return m
	}

	// State: config is set and hash is already known.
	sv := nullVals()
	sv["machine_configuration"] = tftypes.NewValue(tftypes.String, cfgContent)
	sv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, expectedHash)
	stateRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, sv)

	// Plan: same config, hash is Unknown (not yet resolved).
	pv := nullVals()
	pv["machine_configuration"] = tftypes.NewValue(tftypes.String, cfgContent)
	pv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	planRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, pv)

	planObj := tfsdk.Plan{Schema: sch, Raw: planRaw}
	req := frameworkresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sch, Raw: planRaw},
		Plan:   planObj,
		State:  tfsdk.State{Schema: sch, Raw: stateRaw},
	}
	resp := frameworkresource.ModifyPlanResponse{Plan: planObj}

	rmp, ok := r.(frameworkresource.ResourceWithModifyPlan)
	if !ok {
		t.Fatal("resource does not implement ResourceWithModifyPlan")
	}

	rmp.ModifyPlan(ctx, req, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("ModifyPlan returned errors: %v", resp.Diagnostics)
	}

	var plannedHash types.String

	if diags := resp.Plan.GetAttribute(ctx, frameworkpath.Root("machine_configuration_hash"), &plannedHash); diags.HasError() {
		t.Fatalf("GetAttribute returned errors: %v", diags)
	}

	if plannedHash.IsUnknown() {
		t.Fatal("planned machine_configuration_hash is Unknown when config is unchanged")
	}

	if plannedHash.ValueString() != expectedHash {
		t.Fatalf("planned hash %q != expected %q", plannedHash.ValueString(), expectedHash)
	}
}

// testAccTalosMachineConfigUpgradeAndK8sBump separates talos_machine.image (the
// upgrade target) from the talos_version contract and machine.install.image used in
// the machine configuration. isoVersion stays constant
// across steps so the only config diff between steps is kubernetes_version (K8s images).
//
//nolint:unparam // isoVersion pairs with the varying imageTag and pins the booted version explicitly
func testAccTalosMachineConfigUpgradeAndK8sBump(rName, isoVersion, imageTag, k8sVersion string, ignoreK8sDrift bool) string {
	cpuMode := cpuModeDefault
	if os.Getenv("CI") != "" {
		cpuMode = cpuModeCI
	}

	isoURL := fmt.Sprintf(
		"https://github.com/siderolabs/talos/releases/download/%s/metal-amd64.iso",
		isoVersion,
	)

	return fmt.Sprintf(`
resource "talos_machine_secrets" "this" {}

ephemeral "talos_machine_configuration" "this" {
  cluster_name       = "test"
  cluster_endpoint   = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
  machine_type       = "controlplane"
  machine_secrets    = talos_machine_secrets.this.machine_secrets
  talos_version      = %[4]q
  kubernetes_version = %[5]q
  docs               = false
  examples           = false
  config_patches = [
%[8]s
  ]
}

resource "libvirt_volume" "cp" {
  name = %[1]q
  size = 6442450944
}

resource "libvirt_domain" "cp" {
  name     = %[1]q
  firmware = "/usr/share/OVMF/OVMF_CODE_4M.fd"

  nvram {
    file     = "/var/lib/libvirt/qemu/nvram/%[1]s_VARS.fd"
    template = "/usr/share/OVMF/OVMF_VARS_4M.fd"
  }

  lifecycle {
    ignore_changes = [cpu, nvram, disk["url"]]
  }

  cpu {
    mode = %[2]q
  }

  console {
    type        = "pty"
    target_port = "0"
  }

  graphics {
    type        = "vnc"
    listen_type = "address"
  }

  disk {
    url = %[3]q
  }

  disk {
    volume_id = libvirt_volume.cp.id
  }

  boot_device {
    dev = ["cdrom"]
  }

  network_interface {
    network_name   = "default"
    wait_for_lease = true
  }

  vcpu   = "2"
  memory = "4096"
}

resource "talos_machine" "this" {
  node                                   = libvirt_domain.cp.network_interface[0].addresses[0]
  endpoint                               = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration                   = talos_machine_secrets.this.client_configuration
  machine_configuration_wo               = ephemeral.talos_machine_configuration.this.machine_configuration
  image                                  = "ghcr.io/siderolabs/installer:%[6]s"
  drain_on_upgrade                       = false
  ignore_kubernetes_upgrade_drift  = %[7]t

  timeouts = {
    create = "20m"
    update = "60m"
    delete = "5m"
  }
}

resource "talos_machine_bootstrap" "this" {
  depends_on           = [talos_machine.this]
  node                 = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration = talos_machine_secrets.this.client_configuration
}
`, rName, cpuMode, isoURL, isoVersion, k8sVersion, imageTag, ignoreK8sDrift,
		installDiskPatch(isoVersion, "ghcr.io/siderolabs/installer:"+isoVersion))
}

// testAccTalosMachineConfigK8sBumpNoBootstrap is like
// testAccTalosMachineConfigUpgradeAndK8sBump but without talos_machine_bootstrap.
// It is used by tests that only need to verify machine_configuration_hash stability
// and do not need a running Kubernetes cluster (which requires bootstrap + etcd).
//
//nolint:unparam // ignoreK8sDrift is explicit at the call sites to document the mode under test
func testAccTalosMachineConfigK8sBumpNoBootstrap(rName, talosVersion, k8sVersion string, ignoreK8sDrift bool) string {
	cpuMode := cpuModeDefault
	if os.Getenv("CI") != "" {
		cpuMode = cpuModeCI
	}

	isoURL := fmt.Sprintf(
		"https://github.com/siderolabs/talos/releases/download/%s/metal-amd64.iso",
		talosVersion,
	)

	installerBase := images.InstallerImageRepository("metal")

	return fmt.Sprintf(`
resource "talos_machine_secrets" "this" {}

ephemeral "talos_machine_configuration" "this" {
  cluster_name       = "test"
  cluster_endpoint   = "https://${libvirt_domain.cp.network_interface[0].addresses[0]}:6443"
  machine_type       = "controlplane"
  machine_secrets    = talos_machine_secrets.this.machine_secrets
  talos_version      = %[4]q
  kubernetes_version = %[5]q
  docs               = false
  examples           = false
  config_patches = [
%[8]s
  ]
}

resource "libvirt_volume" "cp" {
  name = %[1]q
  size = 6442450944
}

resource "libvirt_domain" "cp" {
  name     = %[1]q
  firmware = "/usr/share/OVMF/OVMF_CODE_4M.fd"

  nvram {
    file     = "/var/lib/libvirt/qemu/nvram/%[1]s_VARS.fd"
    template = "/usr/share/OVMF/OVMF_VARS_4M.fd"
  }

  lifecycle {
    ignore_changes = [cpu, nvram, disk["url"]]
  }

  cpu {
    mode = %[2]q
  }

  console {
    type        = "pty"
    target_port = "0"
  }

  graphics {
    type        = "vnc"
    listen_type = "address"
  }

  disk {
    url = %[3]q
  }

  disk {
    volume_id = libvirt_volume.cp.id
  }

  boot_device {
    dev = ["cdrom"]
  }

  network_interface {
    network_name   = "default"
    wait_for_lease = true
  }

  vcpu   = "2"
  memory = "4096"
}

resource "talos_machine" "this" {
  node                                   = libvirt_domain.cp.network_interface[0].addresses[0]
  endpoint                               = libvirt_domain.cp.network_interface[0].addresses[0]
  client_configuration                   = talos_machine_secrets.this.client_configuration
  machine_configuration_wo               = ephemeral.talos_machine_configuration.this.machine_configuration
  image                                  = "%[6]s:%[4]s"
  drain_on_upgrade                       = false
  ignore_kubernetes_upgrade_drift  = %[7]t

  timeouts = {
    create = "20m"
    update = "60m"
    delete = "5m"
  }
}
`, rName, cpuMode, isoURL, talosVersion, k8sVersion, installerBase, ignoreK8sDrift,
		installDiskPatch(talosVersion, fmt.Sprintf("%s:%s", installerBase, talosVersion)))
}

// TestModifyPlan_OnlyK8sImagesChanged_HashIsKnown verifies the core ownership
// boundary: when the user bumps kubernetes_version in talos_machine_configuration,
// the only fields that differ between the new and the stored configs are the five
// upgrade-k8s-managed image fields. ModifyPlan must NOT mark the hash as Unknown
// in that case — that would force a re-apply, bypassing talos_cluster's sequential
// upgrade procedure and restarting all kubelets in parallel.
func TestModifyPlan_OnlyK8sImagesChanged_HashIsKnown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := talos.NewTalosMachineResource()

	var schemaResp frameworkresource.SchemaResponse

	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)

	sch := schemaResp.Schema

	storedConfig := `version: v1alpha1
machine:
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.35.4
cluster:
  apiServer:
    image: registry.k8s.io/kube-apiserver:v1.35.4
`
	bumpedConfig := `version: v1alpha1
machine:
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.36.0
cluster:
  apiServer:
    image: registry.k8s.io/kube-apiserver:v1.36.0
`
	storedHash, _ := talos.K8sManagedConfigHash([]byte(storedConfig))

	schTFType, ok := sch.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("schema TerraformType is not tftypes.Object")
	}

	nullVals := func() map[string]tftypes.Value {
		m := make(map[string]tftypes.Value, len(schTFType.AttributeTypes))
		for name, typ := range schTFType.AttributeTypes {
			m[name] = tftypes.NewValue(typ, nil)
		}

		return m
	}

	// State holds the previous applied config and its (normalized) hash.
	sv := nullVals()
	sv["machine_configuration"] = tftypes.NewValue(tftypes.String, storedConfig)
	sv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, storedHash)
	sv["ignore_kubernetes_upgrade_drift"] = tftypes.NewValue(tftypes.Bool, true)
	stateRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, sv)

	// Plan has the bumped K8s image fields — but no structural change.
	pv := nullVals()
	pv["machine_configuration"] = tftypes.NewValue(tftypes.String, bumpedConfig)
	pv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	pv["ignore_kubernetes_upgrade_drift"] = tftypes.NewValue(tftypes.Bool, true)
	planRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, pv)

	planObj := tfsdk.Plan{Schema: sch, Raw: planRaw}
	req := frameworkresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sch, Raw: planRaw},
		Plan:   planObj,
		State:  tfsdk.State{Schema: sch, Raw: stateRaw},
	}
	resp := frameworkresource.ModifyPlanResponse{Plan: planObj}

	rmp, ok := r.(frameworkresource.ResourceWithModifyPlan)
	if !ok {
		t.Fatal("resource does not implement ResourceWithModifyPlan")
	}

	rmp.ModifyPlan(ctx, req, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("ModifyPlan returned errors: %v", resp.Diagnostics)
	}

	var plannedHash types.String

	if diags := resp.Plan.GetAttribute(ctx, frameworkpath.Root("machine_configuration_hash"), &plannedHash); diags.HasError() {
		t.Fatalf("GetAttribute returned errors: %v", diags)
	}

	if plannedHash.IsUnknown() {
		t.Fatal("planned hash is Unknown when only K8s image fields changed with experimental flag — talos_machine would re-apply config and bypass upgrade-k8s")
	}

	if plannedHash.ValueString() != storedHash {
		t.Fatalf("planned hash %q != stored %q — hash should be unchanged when only K8s images differ", plannedHash.ValueString(), storedHash)
	}
}

// TestModifyPlan_WithoutFlag_K8sImageChangeTriggersUpdate verifies that when
// ignore_kubernetes_upgrade_drift is false (the default), a kubernetes_version
// bump DOES mark the hash Unknown and trigger a re-apply. This is the standard
// Terraform drift-detection behavior.
func TestModifyPlan_WithoutFlag_K8sImageChangeTriggersUpdate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := talos.NewTalosMachineResource()

	var schemaResp frameworkresource.SchemaResponse

	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)

	sch := schemaResp.Schema

	storedConfig := `version: v1alpha1
machine:
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.35.4
cluster:
  apiServer:
    image: registry.k8s.io/kube-apiserver:v1.35.4
`
	bumpedConfig := `version: v1alpha1
machine:
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.36.0
cluster:
  apiServer:
    image: registry.k8s.io/kube-apiserver:v1.36.0
`
	// storedHash computed with NormalizedConfigHash (flag=false, the default).
	storedHash, _ := talos.NormalizedConfigHash([]byte(storedConfig))

	schTFType, ok := sch.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("schema TerraformType is not tftypes.Object")
	}

	nullVals := func() map[string]tftypes.Value {
		m := make(map[string]tftypes.Value, len(schTFType.AttributeTypes))
		for name, typ := range schTFType.AttributeTypes {
			m[name] = tftypes.NewValue(typ, nil)
		}

		return m
	}

	// ignore_kubernetes_upgrade_drift is null (not set) — default false behavior.
	sv := nullVals()
	sv["machine_configuration"] = tftypes.NewValue(tftypes.String, storedConfig)
	sv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, storedHash)
	stateRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, sv)

	pv := nullVals()
	pv["machine_configuration"] = tftypes.NewValue(tftypes.String, bumpedConfig)
	pv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	planRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, pv)

	planObj := tfsdk.Plan{Schema: sch, Raw: planRaw}
	req := frameworkresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sch, Raw: planRaw},
		Plan:   planObj,
		State:  tfsdk.State{Schema: sch, Raw: stateRaw},
	}
	resp := frameworkresource.ModifyPlanResponse{Plan: planObj}

	rmp, ok := r.(frameworkresource.ResourceWithModifyPlan)
	if !ok {
		t.Fatal("resource does not implement ResourceWithModifyPlan")
	}

	rmp.ModifyPlan(ctx, req, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("ModifyPlan returned errors: %v", resp.Diagnostics)
	}

	var plannedHash types.String

	if diags := resp.Plan.GetAttribute(ctx, frameworkpath.Root("machine_configuration_hash"), &plannedHash); diags.HasError() {
		t.Fatalf("GetAttribute returned errors: %v", diags)
	}

	if !plannedHash.IsUnknown() {
		t.Fatalf("planned hash is not Unknown when k8s images changed without experimental flag — drift was not detected (hash: %s)", plannedHash.ValueString())
	}
}

// TestModifyPlan_StructuralChange_HashIsUnknown verifies that real structural
// changes (anything other than the five K8s image fields) still trigger a
// re-apply by marking the hash Unknown.
func TestModifyPlan_StructuralChange_HashIsUnknown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := talos.NewTalosMachineResource()

	var schemaResp frameworkresource.SchemaResponse

	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)

	sch := schemaResp.Schema

	storedConfig := `machine:
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.35.4
`
	changedConfig := `machine:
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.35.4
  kernel:
    modules:
      - name: br_netfilter
`
	storedHash, _ := talos.K8sManagedConfigHash([]byte(storedConfig))

	schTFType, ok := sch.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("schema TerraformType is not tftypes.Object")
	}

	nullVals := func() map[string]tftypes.Value {
		m := make(map[string]tftypes.Value, len(schTFType.AttributeTypes))
		for name, typ := range schTFType.AttributeTypes {
			m[name] = tftypes.NewValue(typ, nil)
		}

		return m
	}

	sv := nullVals()
	sv["machine_configuration"] = tftypes.NewValue(tftypes.String, storedConfig)
	sv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, storedHash)
	sv["ignore_kubernetes_upgrade_drift"] = tftypes.NewValue(tftypes.Bool, true)
	stateRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, sv)

	pv := nullVals()
	pv["machine_configuration"] = tftypes.NewValue(tftypes.String, changedConfig)
	pv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	pv["ignore_kubernetes_upgrade_drift"] = tftypes.NewValue(tftypes.Bool, true)
	planRaw := tftypes.NewValue(tftypes.Object{AttributeTypes: schTFType.AttributeTypes}, pv)

	planObj := tfsdk.Plan{Schema: sch, Raw: planRaw}
	req := frameworkresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sch, Raw: planRaw},
		Plan:   planObj,
		State:  tfsdk.State{Schema: sch, Raw: stateRaw},
	}
	resp := frameworkresource.ModifyPlanResponse{Plan: planObj}

	rmp, ok := r.(frameworkresource.ResourceWithModifyPlan)
	if !ok {
		t.Fatal("resource does not implement ResourceWithModifyPlan")
	}

	rmp.ModifyPlan(ctx, req, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("ModifyPlan returned errors: %v", resp.Diagnostics)
	}

	var plannedHash types.String

	if diags := resp.Plan.GetAttribute(ctx, frameworkpath.Root("machine_configuration_hash"), &plannedHash); diags.HasError() {
		t.Fatalf("GetAttribute returned errors: %v", diags)
	}

	if !plannedHash.IsUnknown() {
		t.Fatal("planned hash is not Unknown when structural config changed — drift would go undetected")
	}
}

// TestModifyPlan_ShowConfigDiff_NodeChanged verifies that no diff is requested when node changes: the
// resource is replaced, and the endpoint in the plan can still be the old node's address.
func TestModifyPlan_ShowConfigDiff_NodeChanged(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	r := talos.NewTalosMachineResource()

	var schemaResp frameworkresource.SchemaResponse

	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)

	sch := schemaResp.Schema

	bundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), nil)
	if err != nil {
		t.Fatal(err)
	}

	cc, err := talos.GenerateClientConfigurationWithTTL(bundle, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	schTFType, ok := sch.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("schema TerraformType is not tftypes.Object")
	}

	clientType, ok := schTFType.AttributeTypes["client_configuration"].(tftypes.Object)
	if !ok {
		t.Fatal("client_configuration is not an object")
	}

	clientConfig := tftypes.NewValue(clientType, map[string]tftypes.Value{
		"ca_certificate":     tftypes.NewValue(tftypes.String, cc.CA.ValueString()),
		"client_certificate": tftypes.NewValue(tftypes.String, cc.Cert.ValueString()),
		"client_key":         tftypes.NewValue(tftypes.String, cc.Key.ValueString()),
	})

	values := func(node, endpoint, config string) map[string]tftypes.Value {
		m := make(map[string]tftypes.Value, len(schTFType.AttributeTypes))
		for name, typ := range schTFType.AttributeTypes {
			m[name] = tftypes.NewValue(typ, nil)
		}

		m["node"] = tftypes.NewValue(tftypes.String, node)
		if endpoint != "" {
			m["endpoint"] = tftypes.NewValue(tftypes.String, endpoint)
		}

		m["machine_configuration"] = tftypes.NewValue(tftypes.String, config)
		m["client_configuration"] = clientConfig
		m["show_config_diff"] = tftypes.NewValue(tftypes.Bool, true)

		return m
	}

	objType := tftypes.Object{AttributeTypes: schTFType.AttributeTypes}

	sv := values("127.0.0.1", "127.0.0.1", "machine:\n  type: controlplane\n")
	sv["machine_configuration_hash"] = tftypes.NewValue(tftypes.String, "stale")

	// endpoint is omitted in the configuration, so the plan holds the prior value
	configRaw := tftypes.NewValue(objType, values("127.0.0.2", "", "machine:\n  type: worker\n"))
	planRaw := tftypes.NewValue(objType, values("127.0.0.2", "127.0.0.1", "machine:\n  type: worker\n"))

	planObj := tfsdk.Plan{Schema: sch, Raw: planRaw}
	req := frameworkresource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sch, Raw: configRaw},
		Plan:   planObj,
		State:  tfsdk.State{Schema: sch, Raw: tftypes.NewValue(objType, sv)},
	}
	resp := frameworkresource.ModifyPlanResponse{Plan: planObj}

	rmp, ok := r.(frameworkresource.ResourceWithModifyPlan)
	if !ok {
		t.Fatal("resource does not implement ResourceWithModifyPlan")
	}

	rmp.ModifyPlan(ctx, req, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("ModifyPlan returned errors: %v", resp.Diagnostics)
	}

	if len(resp.Diagnostics) > 0 {
		t.Fatalf("a diff was requested although node changed: %v", resp.Diagnostics)
	}
}

// TestNodeRequiresReplace verifies that `node` carries RequiresReplace, so changing
// it triggers destroy-and-recreate rather than an in-place update that would leave
// the resource ID pointing at the old node.
func TestNodeRequiresReplace(t *testing.T) {
	t.Parallel()

	r := talos.NewTalosMachineResource()

	var resp frameworkresource.SchemaResponse

	r.Schema(context.Background(), frameworkresource.SchemaRequest{}, &resp)

	nodeAttr, ok := resp.Schema.Attributes["node"].(schema.StringAttribute)
	if !ok {
		t.Fatal("node attribute not found or wrong type")
	}

	if len(nodeAttr.PlanModifiers) == 0 {
		t.Fatal("node has no plan modifier: a node change triggers Update() instead of replace, leaving id stale")
	}
}

// TestDefaultTimeoutsSufficientForWorstCase verifies that the default Create and
// Update timeouts cover the worst-case internal retry budgets:
//
//	Create: must exceed 35 m (10 m apply + 10 m wait-for-node + 15 m reboot)
//	Update: must exceed 80 m (10+10+60 m with legacy upgrade)
func TestDefaultTimeoutsSufficientForWorstCase(t *testing.T) {
	t.Parallel()

	const (
		applyRetryBudget    = 10 * time.Minute
		waitNodeBudget      = 10 * time.Minute
		rebootBudget        = 15 * time.Minute
		legacyUpgradeBudget = 60 * time.Minute
	)

	// Default timeouts — read from the exported constants in talos_machine_resource.go
	// so this test breaks if someone lowers them below the worst-case threshold.
	defaultCreate := talos.DefaultCreateTimeout
	defaultUpdate := talos.DefaultUpdateTimeout

	worstCaseCreate := applyRetryBudget + waitNodeBudget + rebootBudget        // 35 m
	worstCaseUpdate := applyRetryBudget + waitNodeBudget + legacyUpgradeBudget // 80 m

	if defaultCreate < worstCaseCreate {
		t.Errorf("Create default %v < worst-case %v: operations will time out", defaultCreate, worstCaseCreate)
	}

	if defaultUpdate < worstCaseUpdate {
		t.Errorf("Update default %v < worst-case %v: legacy upgrade will time out", defaultUpdate, worstCaseUpdate)
	}
}

// checkNodeSchematic asserts the Image Factory schematic the node actually booted, read
// from ExtensionStatus the same way `talosctl get extensions` reports it.
//
// State says nothing about whether the installer ran: a skipped upgrade still leaves the
// new image recorded, so only the node can distinguish a real upgrade from a silent no-op.
func checkNodeSchematic(resourceName, wantSchematicID string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		machine, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("resource %s not found in state", resourceName)
		}

		secrets, ok := s.RootModule().Resources["talos_machine_secrets.this"]
		if !ok {
			return fmt.Errorf("talos_machine_secrets.this not found in state")
		}

		node := machine.Primary.Attributes["node"]
		if node == "" {
			return fmt.Errorf("%s has no node attribute", resourceName)
		}

		attrs := secrets.Primary.Attributes

		ca, crt, key := attrs["client_configuration.ca_certificate"],
			attrs["client_configuration.client_certificate"],
			attrs["client_configuration.client_key"]
		if ca == "" || crt == "" || key == "" {
			return fmt.Errorf("talos_machine_secrets.this is missing client_configuration in state")
		}

		talosConfig := &clientconfig.Config{
			Context: "acc",
			Contexts: map[string]*clientconfig.Context{
				"acc": {CA: ca, Crt: crt, Key: key},
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		c, err := client.New(ctx, client.WithConfig(talosConfig), client.WithEndpoints(node))
		if err != nil {
			return fmt.Errorf("building talos client for %s: %w", node, err)
		}

		defer c.Close() //nolint:errcheck

		items, err := safe.StateListAll[*runtimeres.ExtensionStatus](client.WithNode(ctx, node), c.State())
		if err != nil {
			return fmt.Errorf("listing extensions on %s: %w", node, err)
		}

		var got string

		for item := range items.All() {
			// Image Factory reports the schematic as a pseudo-extension whose version is
			// the schematic ID.
			if item.TypedSpec().Metadata.Name == "schematic" {
				got = item.TypedSpec().Metadata.Version

				break
			}
		}

		if got == "" {
			return fmt.Errorf("node %s reports no schematic extension; it is not running a factory image", node)
		}

		if got != wantSchematicID {
			return fmt.Errorf(
				"node %s is running schematic %s, want %s — the image change never reached the node (issue #377)",
				node, got, wantSchematicID,
			)
		}

		return nil
	}
}
