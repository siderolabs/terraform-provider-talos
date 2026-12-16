// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	cosiresource "github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	cosistate "github.com/cosi-project/runtime/pkg/state"
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/retry"
	gokubernetes "github.com/siderolabs/go-kubernetes/kubernetes"
	"github.com/siderolabs/talos/cmd/talosctl/pkg/talos/action"
	"github.com/siderolabs/talos/cmd/talosctl/pkg/talos/nodedrain"
	"github.com/siderolabs/talos/pkg/images"
	commonapi "github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	configresource "github.com/siderolabs/talos/pkg/machinery/resources/config"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	serviceres "github.com/siderolabs/talos/pkg/machinery/resources/v1alpha1"
	talosreporter "github.com/siderolabs/talos/pkg/reporter"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// DefaultCreateTimeout and DefaultUpdateTimeout are the out-of-the-box defaults
// for talos_machine timeouts. Exported so tests can assert they cover the
// worst-case internal retry budgets without duplicating magic numbers.
// talosMachineDefaultTimeout extends them for the opt-in waits.
const (
	DefaultCreateTimeout = 40 * time.Minute // 10m apply + 10m wait-for-node + 15m create reboot + margin
	DefaultUpdateTimeout = 90 * time.Minute // above + 60m legacy upgrade poll + margin
)

// talosMachineDefaultTimeout returns base plus the longest time the waits
// enabled in the configuration can take, so they do not shorten the time left
// for the apply and upgrade of users who leave timeouts unset.
func talosMachineDefaultTimeout(base time.Duration, waitForControlPlane, tryMode bool) time.Duration {
	if waitForControlPlane {
		base += controlPlaneProbeTimeout + defaultControlPlaneWaitTiming.Timeout
	}

	if tryMode {
		// Confirming ends before Talos rolls the change back.
		base += defaultTryApplyTiming.RollbackAfter
	}

	return base
}

// ReadLivenessTimeout bounds how long Read() retries the liveness probe before
// giving up on a node. It only needs to absorb an ordinary reboot window
// (netboot, kernel upgrade, a brief network partition), not a full boot cycle —
// exported so tests can assert against it without duplicating the value.
const ReadLivenessTimeout = 2 * time.Minute

// clientOpFunc matches the signature of talosClientOp and lets unit tests inject
// a mock into talosMachineUpgradeLegacy without touching any pre-existing file.
type clientOpFunc func(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, fn func(nodeCtx context.Context, c *client.Client) error) error

type talosMachineResource struct{}

var (
	_ resource.Resource                   = &talosMachineResource{}
	_ resource.ResourceWithModifyPlan     = &talosMachineResource{}
	_ resource.ResourceWithValidateConfig = &talosMachineResource{}
	_ resource.ResourceWithImportState    = &talosMachineResource{}
)

type talosMachineResourceModel struct {
	OnDestroy                    *onDestroyOptions     `tfsdk:"on_destroy"`
	ID                           types.String          `tfsdk:"id"`
	MachineConfigurationHash     types.String          `tfsdk:"machine_configuration_hash"`
	KubeconfigWO                 types.String          `tfsdk:"kubeconfig_wo"`
	Endpoint                     types.String          `tfsdk:"endpoint"`
	ClientConfiguration          basetypes.ObjectValue `tfsdk:"client_configuration"`
	ClientConfigurationWO        basetypes.ObjectValue `tfsdk:"client_configuration_wo"`
	Kubeconfig                   types.String          `tfsdk:"kubeconfig"`
	MachineConfiguration         types.String          `tfsdk:"machine_configuration"`
	Image                        types.String          `tfsdk:"image"`
	MachineConfigurationWO       types.String          `tfsdk:"machine_configuration_wo"`
	RebootMode                   types.String          `tfsdk:"reboot_mode"`
	Timeouts                     timeouts.Value        `tfsdk:"timeouts"`
	Node                         types.String          `tfsdk:"node"`
	DrainTimeout                 types.String          `tfsdk:"drain_timeout"`
	DrainOnUpgrade               types.Bool            `tfsdk:"drain_on_upgrade"`
	IgnoreKubernetesUpgradeDrift types.Bool            `tfsdk:"ignore_kubernetes_upgrade_drift"`
	WaitForControlPlane          types.Bool            `tfsdk:"wait_for_control_plane"`
	TryMode                      types.Bool            `tfsdk:"try_mode"`
}

// NewTalosMachineResource implements the resource.Resource interface.
func NewTalosMachineResource() resource.Resource {
	return &talosMachineResource{}
}

func (r *talosMachineResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_machine"
}

func (r *talosMachineResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages a Talos node: applies machine configuration and keeps the Talos OS version in sync.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"node": schema.StringAttribute{
				Required:    true,
				Description: "The IP address or hostname of the Talos node.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"endpoint": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "The endpoint to use when connecting to the node. Defaults to node.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"client_configuration": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "The Talos client configuration. Use client_configuration_wo when using ephemeral resources.",
				Attributes: map[string]schema.Attribute{
					"ca_certificate": schema.StringAttribute{
						Required:    true,
						Description: "The client CA certificate.",
					},
					"client_certificate": schema.StringAttribute{
						Required:    true,
						Description: "The client certificate.",
					},
					"client_key": schema.StringAttribute{
						Required:    true,
						Sensitive:   true,
						Description: "The client key.",
					},
				},
			},
			"client_configuration_wo": schema.SingleNestedAttribute{
				Optional:    true,
				WriteOnly:   true,
				Description: "Write-only variant of client_configuration for use with ephemeral resources. Requires Terraform 1.11+.",
				Attributes: map[string]schema.Attribute{
					"ca_certificate": schema.StringAttribute{
						Required:    true,
						WriteOnly:   true,
						Description: "The client CA certificate.",
					},
					"client_certificate": schema.StringAttribute{
						Required:    true,
						WriteOnly:   true,
						Description: "The client certificate.",
					},
					"client_key": schema.StringAttribute{
						Required:    true,
						Sensitive:   true,
						WriteOnly:   true,
						Description: "The client key.",
					},
				},
			},
			"machine_configuration": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "The machine configuration YAML to apply. Use machine_configuration_wo when using ephemeral resources.",
			},
			"machine_configuration_wo": schema.StringAttribute{
				Optional:    true,
				WriteOnly:   true,
				Description: "Write-only variant of machine_configuration for use with ephemeral resources. Requires Terraform 1.11+.",
			},
			"image": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "Talos installer image (e.g. `ghcr.io/siderolabs/installer:v1.9.0`). When set, upgrades if running version differs. When omitted, OS version is not managed.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"machine_configuration_hash": schema.StringAttribute{
				Computed:    true,
				Description: "SHA256 hex digest of the machine configuration currently applied on the node. Changes when configuration drifts, triggering a re-apply on the next `terraform apply`.",
			},
			"reboot_mode": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString("DEFAULT"),
				Validators: []validator.String{
					stringvalidator.OneOf("DEFAULT", "POWERCYCLE"),
				},
				Description: "Reboot mode for OS upgrades: DEFAULT or POWERCYCLE.",
			},
			"drain_on_upgrade": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
				Description: "Drain the node before rebooting during an upgrade, then uncordon after. " +
					"On update this requires a healthy Kubernetes cluster. On create, a node that has not joined the cluster yet " +
					"is not drained, and a node that is not Ready is drained but not waited for before it is uncordoned. " +
					"A node whose machine config sets skipNodeRegistration is never drained. A failed drain uncordons the node, and a node " +
					"that does not come back Ready after the upgrade stays cordoned. See the resource guide for details. " +
					"Use depends_on to sequence upgrades across nodes.",
			},
			"drain_timeout": schema.StringAttribute{
				Optional: true,
				Computed: true,
				// Matches nodedrain.DefaultDrainTimeout as an independent literal, not a
				// reference: this is our own stable default, not a mirror of upstream's.
				Default: stringdefault.StaticString("5m"),
				Description: "Maximum time to wait for pod eviction to complete when draining the node, as a Go " +
					"duration string (e.g. \"10m\"). Only used when drain_on_upgrade = true. Raise this if pods " +
					"take longer than 5m to evict, e.g. when a CSI driver like Longhorn relocates volume replicas. " +
					"This runs inside the update (or create) timeout, so also raise `timeouts.update` (or " +
					"`timeouts.create`) if it does not already leave enough headroom for drain_timeout.",
				Validators: []validator.String{
					goDurationValid(),
					positiveDurationValid(),
				},
			},
			"ignore_kubernetes_upgrade_drift": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Experimental: when true, talos_machine ignores Kubernetes component image " +
					"tag changes owned by talos_cluster/upgrade-k8s, preventing drift detection from " +
					"interfering with graceful Kubernetes upgrades. Safe to use — enabling or disabling " +
					"causes at most a one-time apply to refresh the config hash. Cannot be guaranteed " +
					"to work with all future Talos versions: if upgrade-k8s manages additional image " +
					"fields in a future release, this attribute must be updated to match.",
			},
			"wait_for_control_plane": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "After applying configuration to a control plane node whose kube-apiserver is Ready, " +
					"wait until kube-apiserver, kube-controller-manager and kube-scheduler run the applied " +
					"configuration and are Ready again. Combined with -parallelism=1 or depends_on between " +
					"control plane nodes, this restarts the control plane one node at a time. Requires kubeconfig " +
					"or kubeconfig_wo. No-op on workers and before the cluster is bootstrapped. The wait never fails " +
					"the apply: if it cannot run or does not finish within 10 minutes, Terraform shows a warning. " +
					"On Talos before 1.14, an apply that reboots the node does not wait.",
			},
			"try_mode": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Apply configuration changes to a running node in Talos try mode. Talos rolls the change back " +
					"after 1 minute unless the provider confirms it, which the provider does once the node is still " +
					"reachable through the Talos API 10 seconds after the apply. A change that cuts the node off from the " +
					"provider is rolled back and the apply fails; reachability from other nodes is not checked. " +
					"Adds about 10 seconds to every configuration change. Do not use it for changes that move the address the provider connects to (endpoint or node). " +
					"Nodes in maintenance mode and, on Talos before 1.14, changes that need a reboot are applied without try mode.",
			},
			"kubeconfig": schema.StringAttribute{
				Optional:  true,
				Sensitive: true,
				Description: "Kubeconfig used to drain and uncordon the node during upgrades and for wait_for_control_plane. " +
					"Required when drain_on_upgrade = true and image is set, or when wait_for_control_plane = true. " +
					"Provide talos_cluster_kubeconfig.this.kubeconfig_raw. " +
					"Use kubeconfig_wo when using ephemeral resources.",
			},
			"kubeconfig_wo": schema.StringAttribute{
				Optional:    true,
				WriteOnly:   true,
				Sensitive:   true,
				Description: "Write-only variant of kubeconfig. Requires Terraform 1.11+.",
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{
				Create: true,
				Update: true,
				Delete: true,
			}),
			"on_destroy": schema.SingleNestedAttribute{
				Description:         "Actions to be taken on destroy, if `reset` is not set this is a no-op.",
				MarkdownDescription: onDestroyMarkDownDescription,
				Optional:            true,
				Attributes: map[string]schema.Attribute{
					"reset": schema.BoolAttribute{
						Description: "Reset the machine to the initial state (STATE and EPHEMERAL will be wiped).",
						Optional:    true,
						Computed:    true,
						Default:     booldefault.StaticBool(false),
					},
					"graceful": schema.BoolAttribute{
						Description: "Graceful indicates whether node should leave etcd before the reset.",
						Optional:    true,
						Computed:    true,
						Default:     booldefault.StaticBool(true),
					},
					"reboot": schema.BoolAttribute{
						Description: "Reboot indicates whether node should reboot or halt after resetting.",
						Optional:    true,
						Computed:    true,
						Default:     booldefault.StaticBool(false),
					},
				},
			},
		},
	}
}

func (r *talosMachineResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg talosMachineResourceModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)

	if resp.Diagnostics.HasError() {
		return
	}

	clientSet := !cfg.ClientConfiguration.IsNull()
	clientWOSet := !cfg.ClientConfigurationWO.IsNull()

	if !clientSet && !clientWOSet {
		resp.Diagnostics.AddError(
			"Missing client configuration",
			"Exactly one of client_configuration or client_configuration_wo must be set.",
		)
	}

	if clientSet && clientWOSet {
		resp.Diagnostics.AddError(
			"Conflicting client configuration",
			"Only one of client_configuration or client_configuration_wo can be set, not both.",
		)
	}

	cfgSet := !cfg.MachineConfiguration.IsNull()
	cfgWOSet := !cfg.MachineConfigurationWO.IsNull()

	if !cfgSet && !cfgWOSet {
		resp.Diagnostics.AddError(
			"Missing machine configuration",
			"Exactly one of machine_configuration or machine_configuration_wo must be set.",
		)
	}

	if cfgSet && cfgWOSet {
		resp.Diagnostics.AddError(
			"Conflicting machine configuration",
			"Only one of machine_configuration or machine_configuration_wo can be set, not both.",
		)
	}

	validateTalosMachineKubeconfig(&cfg, &resp.Diagnostics)
}

// validateTalosMachineKubeconfig requires a kubeconfig for the features that talk
// to the Kubernetes API: drain during OS upgrades and wait_for_control_plane.
func validateTalosMachineKubeconfig(cfg *talosMachineResourceModel, diags *diag.Diagnostics) {
	if !cfg.Kubeconfig.IsNull() && !cfg.KubeconfigWO.IsNull() {
		diags.AddError(
			"Conflicting kubeconfig",
			"Only one of kubeconfig or kubeconfig_wo can be set, not both.",
		)
	}

	// drain only runs during OS upgrades (when image is managed), so only require
	// kubeconfig when image is also set. drain_on_upgrade defaults to true, so treat
	// null the same as true. Skip unknown — can't evaluate references at validate time.
	imageManaged := !cfg.Image.IsNull() && !cfg.Image.IsUnknown()
	drainEnabled := cfg.DrainOnUpgrade.IsNull() || (!cfg.DrainOnUpgrade.IsUnknown() && cfg.DrainOnUpgrade.ValueBool())

	if imageManaged && drainEnabled && kubeconfigMissing(cfg) {
		diags.AddError(
			"Missing kubeconfig for drain",
			"drain_on_upgrade = true requires kubeconfig or kubeconfig_wo when image is set. "+
				"Provide ephemeral.talos_cluster_kubeconfig.this.kubeconfig_raw via kubeconfig_wo.",
		)
	}

	if cfg.WaitForControlPlane.ValueBool() && kubeconfigMissing(cfg) {
		diags.AddError(
			"Missing kubeconfig for control plane wait",
			"wait_for_control_plane = true requires kubeconfig or kubeconfig_wo. "+
				"Provide ephemeral.talos_cluster_kubeconfig.this.kubeconfig_raw via kubeconfig_wo.",
		)
	}
}

// kubeconfigMissing reports whether neither kubeconfig nor kubeconfig_wo carries a
// usable value. Empty strings are treated the same as null — they would fail to parse
// at runtime and produce a less clear error than the ValidateConfig message.
func kubeconfigMissing(cfg *talosMachineResourceModel) bool {
	// unknown = reference not yet resolved (e.g. ephemeral resource); skip validation.
	absent := func(s types.String) bool {
		return !s.IsUnknown() && (s.IsNull() || strings.TrimSpace(s.ValueString()) == "")
	}

	return absent(cfg.Kubeconfig) && absent(cfg.KubeconfigWO)
}

func (r *talosMachineResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}

	var plan talosMachineResourceModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Read config to distinguish "endpoint omitted" (null) from "endpoint unknown reference".
	// Write-only attrs are also only available in Config, not Plan.
	var cfgFromConfig talosMachineResourceModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &cfgFromConfig)...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Default endpoint to node only when the user didn't provide endpoint in config at all.
	// When endpoint is an unknown reference (e.g. libvirt IP not yet known), cfgFromConfig.Endpoint
	// is unknown (not null), so we skip defaulting and leave the plan value as-is.
	if cfgFromConfig.Endpoint.IsNull() && !plan.Node.IsUnknown() && !plan.Node.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("endpoint"), plan.Node)...)

		if resp.Diagnostics.HasError() {
			return
		}
	}

	if !cfgFromConfig.MachineConfigurationWO.IsNull() {
		plan.MachineConfigurationWO = cfgFromConfig.MachineConfigurationWO
	}

	cfgBytes := resolveMachineConfigBytesFromModel(&plan)
	if len(cfgBytes) == 0 {
		// Input is unknown or absent — mark hash unknown so Terraform expects a change.
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("machine_configuration_hash"), types.StringUnknown())...)

		return
	}

	desiredHash, stripped := computeConfigHash(cfgBytes, plan.IgnoreKubernetesUpgradeDrift.ValueBool())
	if !stripped {
		tflog.Warn(ctx, "computeConfigHash: failed to normalize config; hash covers raw config bytes")
	}

	var state talosMachineResourceModel

	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)

		if resp.Diagnostics.HasError() {
			return
		}
	}

	if state.MachineConfigurationHash.ValueString() != desiredHash {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("machine_configuration_hash"), types.StringUnknown())...)
	} else {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("machine_configuration_hash"), state.MachineConfigurationHash)...)
	}
}

func (r *talosMachineResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan talosMachineResourceModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Write-only attrs live only in Config.
	var cfgModel talosMachineResourceModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &cfgModel)...)

	if resp.Diagnostics.HasError() {
		return
	}

	if !cfgModel.ClientConfigurationWO.IsNull() {
		plan.ClientConfigurationWO = cfgModel.ClientConfigurationWO
	}

	if !cfgModel.MachineConfigurationWO.IsNull() {
		plan.MachineConfigurationWO = cfgModel.MachineConfigurationWO
	}

	if !cfgModel.KubeconfigWO.IsNull() {
		plan.KubeconfigWO = cfgModel.KubeconfigWO
	}

	talosConfig, resolvedClientConfig, err := resolveTalosMachineClientConfig(ctx, &plan)
	if err != nil {
		resp.Diagnostics.AddError("failed to build talos config", err.Error())

		return
	}

	// Only persist client_configuration when the non-write-only variant was used.
	// When client_configuration_wo is used the planned value is null; setting it here
	// would produce an "inconsistent values for sensitive attribute" error from Terraform.
	if cfgModel.ClientConfigurationWO.IsNull() {
		plan.ClientConfiguration = resolvedClientConfig
	}

	timeout, diags := plan.Timeouts.Create(ctx, talosMachineDefaultTimeout(DefaultCreateTimeout, plan.WaitForControlPlane.ValueBool(), plan.TryMode.ValueBool()))
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	ctxDeadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cfgBytes := resolveMachineConfigBytesFromModel(&plan)
	if len(cfgBytes) == 0 {
		resp.Diagnostics.AddError("missing machine configuration", "machine_configuration or machine_configuration_wo must be provided")

		return
	}

	endpoint := talosMachineEffectiveEndpoint(&plan)

	if err := talosMachineApplyConfig(ctxDeadline, endpoint, talosConfig, cfgBytes, &plan, &resp.Diagnostics); err != nil {
		resp.Diagnostics.AddError("error applying machine configuration", err.Error())

		return
	}

	cfgHash, stripped := computeConfigHash(cfgBytes, plan.IgnoreKubernetesUpgradeDrift.ValueBool())
	if !stripped {
		tflog.Warn(ctx, "computeConfigHash: failed to normalize config; hash covers raw config bytes")
	}

	plan.MachineConfigurationHash = types.StringValue(cfgHash)

	if !plan.Image.IsNull() {
		if err := talosMachineUpgradeIfNeeded(ctxDeadline, endpoint, plan.Node.ValueString(), talosConfig, &plan, upgradeFromCreate); err != nil {
			resp.Diagnostics.AddError("error upgrading Talos", err.Error())

			return
		}
	}

	plan.ID = types.StringValue(plan.Node.ValueString())
	plan.Endpoint = types.StringValue(endpoint)

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *talosMachineResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state talosMachineResourceModel

	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Write-only credentials are not persisted to state. Skip the live refresh
	// rather than failing — drift detection is unavailable in this mode.
	if state.ClientConfiguration.IsNull() {
		return
	}

	talosConfig, _, err := resolveTalosMachineClientConfig(ctx, &state)
	if err != nil {
		resp.Diagnostics.AddError("failed to build talos config from state", err.Error())

		return
	}

	endpoint := talosMachineEffectiveEndpoint(&state)

	versionResp, err := talosMachineWaitReachable(ctx, endpoint, state.Node.ValueString(), talosConfig, talosClientOp)
	if err != nil {
		if errors.Is(err, errInvalidClientCredentials) {
			// The stored client_configuration cannot be parsed into a certificate — no
			// amount of retrying the node fixes that. Fail loudly rather than spending
			// the whole ReadLivenessTimeout window retrying a guaranteed-fail dial and
			// then reporting it as if the node were merely unreachable.
			resp.Diagnostics.AddError("invalid talos_machine client credentials", err.Error())

			return
		}

		// Unreachable for the whole retry window: could be a node mid-reboot (netboot,
		// kernel upgrade, a network blip) or a genuinely decommissioned machine — a
		// Version RPC failure cannot tell those apart, so this is not a positive signal
		// the resource is gone. Leave state untouched rather than guessing, same reflex
		// as the COSI hash read below, which also treats its own failure as non-fatal.
		resp.Diagnostics.AddWarning(
			"could not refresh talos_machine",
			fmt.Sprintf(
				"The node did not become reachable within %s: %s. Leaving the prior state untouched. "+
					"If this machine was intentionally decommissioned, remove it from state manually "+
					"(terraform state rm) instead of letting the next apply recreate it.",
				ReadLivenessTimeout, err,
			),
		)

		return
	}

	if len(versionResp.Messages) > 0 {
		base := state.Image.ValueString()
		if base == "" {
			base = images.InstallerImageRepository("metal")
		}

		state.Image = types.StringValue(replaceImageTag(base, versionResp.Messages[0].Version.Tag))
	}

	// Fetch the applied config hash from COSI to detect out-of-band drift.
	// Non-fatal: leave hash stale if COSI is unavailable.
	//
	// Note: the hash format changed from raw sha256(bytes) to
	// NormalizedConfigHash (sha256 of YAML-normalized config) in
	// v0.12.0-alpha.5. Existing state from earlier alphas holds the old format.
	// On the first plan after upgrade the hashes will not match, triggering a
	// one-time config re-apply. The re-apply is safe: the config is unchanged
	// and Talos will not reboot for a no-op. No StateUpgraders migration is
	// provided since only alpha versions are affected.
	if cfgHash, err := talosMachineLiveConfigHash(
		ctx,
		endpoint,
		state.Node.ValueString(),
		talosConfig,
		state.IgnoreKubernetesUpgradeDrift.ValueBool(),
	); err == nil {
		state.MachineConfigurationHash = types.StringValue(cfgHash)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// errInvalidClientCredentials marks a client_configuration that cannot be parsed
// into a certificate. Unlike node unreachability, retrying never resolves this.
var errInvalidClientCredentials = errors.New("invalid client credentials")

// talosMachineWaitReachable retries a plain Version RPC for up to
// ReadLivenessTimeout, absorbing the kind of brief unreachability a normal
// reboot (netboot, kernel upgrade) causes. Past that point it does not classify
// errors — any failure is retried until the deadline, since there is no gRPC
// status that positively identifies "this machine no longer exists" as opposed
// to "this machine is temporarily unreachable".
//
// The one exception is checked once, up front: state.client_configuration
// (e.g. from a manual edit or a partial state write) that cannot be parsed into
// a certificate can never succeed no matter how long this retries, so it fails
// fast instead of behind a misleading ReadLivenessTimeout-long "unreachable".
func talosMachineWaitReachable(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, op clientOpFunc) (*machineapi.VersionResponse, error) {
	if cfgCtx, ok := talosConfig.Contexts[talosConfig.Context]; ok {
		if _, err := client.CertificateFromConfigContext(cfgCtx); err != nil {
			return nil, fmt.Errorf("%w: %w", errInvalidClientCredentials, err)
		}
	}

	var versionResp *machineapi.VersionResponse

	err := retry.RetryContext(ctx, ReadLivenessTimeout, func() *retry.RetryError {
		attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		if err := op(attemptCtx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
			resp, err := c.Version(nodeCtx)
			if err != nil {
				return err
			}

			versionResp = resp

			return nil
		}); err != nil {
			return retry.RetryableError(err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return versionResp, nil
}

func (r *talosMachineResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state talosMachineResourceModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Write-only attrs live only in Config.
	var cfgModel talosMachineResourceModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &cfgModel)...)

	if resp.Diagnostics.HasError() {
		return
	}

	if !cfgModel.ClientConfigurationWO.IsNull() {
		plan.ClientConfigurationWO = cfgModel.ClientConfigurationWO
	}

	if !cfgModel.MachineConfigurationWO.IsNull() {
		plan.MachineConfigurationWO = cfgModel.MachineConfigurationWO
	}

	if !cfgModel.KubeconfigWO.IsNull() {
		plan.KubeconfigWO = cfgModel.KubeconfigWO
	}

	talosConfig, resolvedClientConfig, err := resolveTalosMachineClientConfig(ctx, &plan)
	if err != nil {
		resp.Diagnostics.AddError("failed to build talos config", err.Error())

		return
	}

	if cfgModel.ClientConfigurationWO.IsNull() {
		plan.ClientConfiguration = resolvedClientConfig
	}

	timeout, diags := plan.Timeouts.Update(ctx, talosMachineDefaultTimeout(DefaultUpdateTimeout, plan.WaitForControlPlane.ValueBool(), plan.TryMode.ValueBool()))
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	ctxDeadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	endpoint := talosMachineEffectiveEndpoint(&plan)
	plan.Endpoint = types.StringValue(endpoint)

	// Upgrade OS first so the new config is accepted by the upgraded node.
	// After an import (null prior image) or when only the image tag changed,
	// UpgradeIfNeeded checks the node first, so a node that already runs the
	// planned version and Factory schematic is not pulled, installed, drained
	// or rebooted. Every other image change upgrades unconditionally.
	// postImportAdopt is separate: it only selects the config baseline hash.
	imageChanged := !plan.Image.IsNull() && !plan.Image.Equal(state.Image)
	postImportAdopt := state.Image.IsNull()
	verifyFirst := talosMachineVerifyBeforeUpgrade(state.Image, plan.Image)

	if imageChanged {
		if err := talosMachineUpgradeOnUpdate(
			ctxDeadline,
			endpoint,
			plan.Node.ValueString(),
			talosConfig,
			&plan,
			verifyFirst,
		); err != nil {
			resp.Diagnostics.AddError("error upgrading Talos", err.Error())

			return
		}
	}

	// machine_configuration_hash is Unknown when ModifyPlan detected a change.
	configChanged := plan.MachineConfigurationHash.IsUnknown()

	if configChanged || imageChanged {
		cfgBytes := resolveMachineConfigBytesFromModel(&plan)
		if len(cfgBytes) == 0 {
			resp.Diagnostics.AddError("missing machine configuration", "machine_configuration or machine_configuration_wo must be provided")

			return
		}

		// Skip config apply if the normalized hash is unchanged. This covers:
		// (1) write-only machine_configuration_wo, where ModifyPlan cannot read
		// the config and always marks hash Unknown; (2) a simultaneous Talos OS
		// upgrade where kubernetes_version also changed — with
		// ignore_kubernetes_upgrade_drift=true, K8s images are excluded from the
		// hash and must not be re-applied here; (3) post-import adopt, where
		// state hash is empty — compare against the live COSI config so filling
		// HCL into state does not re-apply an identical machine config.
		configHash, stripped := computeConfigHash(cfgBytes, plan.IgnoreKubernetesUpgradeDrift.ValueBool())
		if !stripped {
			tflog.Warn(ctx, "computeConfigHash: failed to normalize config; hash covers raw config bytes")
		}

		baselineHash, baselineErr := talosMachineConfigBaselineHash(
			ctxDeadline,
			endpoint,
			plan.Node.ValueString(),
			talosConfig,
			state.MachineConfigurationHash.ValueString(),
			plan.IgnoreKubernetesUpgradeDrift.ValueBool(),
			postImportAdopt,
		)
		if baselineErr != nil {
			resp.Diagnostics.AddError(
				"error reading live machine configuration for adopt/update",
				baselineErr.Error(),
			)

			return
		}

		if configHash == baselineHash {
			plan.MachineConfigurationHash = types.StringValue(configHash)
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)

			return
		}

		if err := talosMachineApplyConfig(ctxDeadline, endpoint, talosConfig, cfgBytes, &plan, &resp.Diagnostics); err != nil {
			resp.Diagnostics.AddError("error applying machine configuration", err.Error())

			return
		}

		plan.MachineConfigurationHash = types.StringValue(configHash)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *talosMachineResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state talosMachineResourceModel

	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)

	if resp.Diagnostics.HasError() {
		return
	}

	if state.OnDestroy == nil || !state.OnDestroy.Reset.ValueBool() {
		return
	}

	// During Delete, write-only attrs are not in state; client_configuration (non-wo) is required.
	talosConfig, _, err := resolveTalosMachineClientConfig(ctx, &state)
	if err != nil {
		resp.Diagnostics.AddError("failed to build talos config for destroy", err.Error())

		return
	}

	endpoint := talosMachineEffectiveEndpoint(&state)

	deleteTimeout, diags := state.Timeouts.Delete(ctx, 5*time.Minute)
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	resetRequest := &machineapi.ResetRequest{
		Graceful: state.OnDestroy.Graceful.ValueBool(),
		Reboot:   state.OnDestroy.Reboot.ValueBool(),
		SystemPartitionsToWipe: []*machineapi.ResetPartitionSpec{
			{Label: "STATE", Wipe: true},
			{Label: "EPHEMERAL", Wipe: true},
		},
	}

	actionFn := func(ctx context.Context, c *client.Client) (string, error) {
		return resetGetActorID(ctx, c, resetRequest)
	}

	if err := action.NewTracker(
		newTalosClientFactory(talosConfig, endpoint, []string{state.Node.ValueString()}),
		action.StopAllServicesEventFn,
		actionFn,
		action.WithDebug(false),
		action.WithTimeout(deleteTimeout),
	).Run(ctx); err != nil {
		resp.Diagnostics.AddError("error resetting machine", err.Error())
	}
}

func (r *talosMachineResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	node := strings.TrimSpace(req.ID)
	if node == "" {
		resp.Diagnostics.AddError(
			"failed to import state",
			"import ID must be the Talos node IP address or hostname",
		)

		return
	}

	timeout, diag := basetypes.NewObjectValue(map[string]attr.Type{
		"create": types.StringType,
		"update": types.StringType,
		"delete": types.StringType,
	}, map[string]attr.Value{
		"create": basetypes.NewStringNull(),
		"update": basetypes.NewStringNull(),
		"delete": basetypes.NewStringNull(),
	})
	resp.Diagnostics.Append(diag...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Import only records identity. Read cannot see HCL client_configuration, so
	// image / machine_configuration_hash are filled on the first Update by
	// observing the live node (UpgradeIfNeeded + live COSI hash compare) before
	// any apply/upgrade. Do not treat a post-import plan "update in-place" as a
	// license to mutate the node when HCL already matches reality.
	clientConfig := basetypes.NewObjectNull(map[string]attr.Type{
		"ca_certificate":     types.StringType,
		"client_certificate": types.StringType,
		"client_key":         types.StringType,
	})

	state := talosMachineResourceModel{
		ID:                    basetypes.NewStringValue(node),
		Node:                  basetypes.NewStringValue(node),
		Endpoint:              basetypes.NewStringValue(node),
		ClientConfiguration:   clientConfig,
		ClientConfigurationWO: clientConfig, // write-only: always null in state; typed null required by ObjectType
		Timeouts: timeouts.Value{
			Object: timeout,
		},
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// talosMachineApplyConfig applies the machine configuration to plan's node and
// waits for it to boot. With wait_for_control_plane it then waits for the control
// plane static pods, best effort: whatever keeps that wait from running or
// finishing becomes a warning in diags and never fails the apply.
func talosMachineApplyConfig(ctx context.Context, endpoint string, talosConfig *clientconfig.Config, cfgBytes []byte,
	plan *talosMachineResourceModel, diags *diag.Diagnostics,
) error {
	node := plan.Node.ValueString()

	var (
		cs       kubernetes.Interface
		nodeName string
	)

	if plan.WaitForControlPlane.ValueBool() {
		cs, nodeName = talosMachinePrepareControlPlaneWait(ctx, endpoint, node, talosConfig, talosMachineRawKubeconfig(plan), talosClientOp, diags)
	}

	rebooted, err := talosMachineApplyAndBoot(ctx, endpoint, node, talosConfig, cfgBytes, plan.TryMode.ValueBool(), diags)
	if err != nil {
		return err
	}

	if nodeName != "" {
		talosMachineRunControlPlaneWait(ctx, endpoint, node, talosConfig, talosClientOp, cs, nodeName, rebooted, defaultControlPlaneWaitTiming, diags)
	}

	return nil
}

// talosMachineApplyAndBoot sends the machine configuration and waits for CRI to
// be ready during normal boot (first apply can install and reboot). It reports
// whether Talos reboots the node to apply the configuration.
func talosMachineApplyAndBoot(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, cfgBytes []byte,
	tryMode bool, diags *diag.Diagnostics,
) (bool, error) {
	rebooted, err := talosMachineSendConfig(ctx, endpoint, node, talosConfig, cfgBytes, talosClientOp, tryMode, defaultTryApplyTiming, diags)
	if err != nil {
		return false, err
	}

	// The API also responds during maintenance and early boot. Wait until the
	// node is out of maintenance and CRI is ready before reading extensions or pulling an installer.
	return rebooted, talosMachineWaitForBoot(ctx, endpoint, node, talosConfig, talosClientOp)
}

// talosMachineSendAuto applies the machine configuration in AUTO mode with retry
// and reports whether Talos reboots the node to apply it (Talos before 1.14).
func talosMachineSendAuto(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, cfgBytes []byte, op clientOpFunc) (bool, error) {
	var rebooted bool

	if err := retry.RetryContext(ctx, 10*time.Minute, func() *retry.RetryError {
		if err := op(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
			resp, err := c.ApplyConfiguration(nodeCtx, &machineapi.ApplyConfigurationRequest{
				Mode: machineapi.ApplyConfigurationRequest_AUTO,
				Data: cfgBytes,
			})
			if err != nil {
				return err
			}

			msgs := resp.GetMessages()
			rebooted = len(msgs) > 0 && msgs[0].GetMode() == machineapi.ApplyConfigurationRequest_REBOOT //nolint:staticcheck // Talos before 1.14 still reports it

			return nil
		}); err != nil {
			if s := status.Code(err); s == codes.InvalidArgument {
				return retry.NonRetryableError(err)
			}

			return retry.RetryableError(err)
		}

		return nil
	}); err != nil {
		return false, fmt.Errorf("applying configuration: %w", err)
	}

	return rebooted, nil
}

func talosMachineWaitForBoot(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, op clientOpFunc) error {
	return talosMachineRetryNodeOp(ctx, endpoint, node, talosConfig, op, talosMachineCheckBootReadyOrVersion)
}

// talosMachineRetryNodeOp runs fn against the node for up to 10 minutes, giving
// each attempt 10 seconds, until it succeeds or fails with a non-retryable error.
func talosMachineRetryNodeOp(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, op clientOpFunc,
	fn func(context.Context, *client.Client) error,
) error {
	return retry.RetryContext(ctx, 10*time.Minute, func() *retry.RetryError {
		attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		if err := op(attemptCtx, endpoint, node, talosConfig, fn); err != nil {
			return talosMachineBootRetryError(err)
		}

		return nil
	})
}

func talosMachineBootRetryError(err error) *retry.RetryError {
	if code := status.Code(err); code == codes.PermissionDenied || code == codes.Unauthenticated || code == codes.InvalidArgument {
		return retry.NonRetryableError(err)
	}

	return retry.RetryableError(err)
}

// Fall back to Version when the role cannot read runtime resources.
func talosMachineCheckBootReadyOrVersion(ctx context.Context, c *client.Client) error {
	err := talosMachineCheckBootReady(ctx, c)
	if status.Code(err) != codes.PermissionDenied {
		return err
	}

	_, err = c.Version(ctx)

	return err
}

func talosMachineCheckBootReady(ctx context.Context, c *client.Client) error {
	machine, err := safe.StateGet[*runtimeres.MachineStatus](ctx, c.State(), runtimeres.NewMachineStatus().Metadata())
	if err != nil {
		return fmt.Errorf("reading machine boot status: %w", err)
	}

	if stage := machine.TypedSpec().Stage; stage != runtimeres.MachineStageBooting && stage != runtimeres.MachineStageRunning {
		return fmt.Errorf("waiting for normal boot: stage is %s", stage)
	}

	// Talos 1.14 keeps this status at waiting-for-reboot until the first
	// install's reboot has actually happened. Older Talos has no such resource.
	install, err := safe.StateGet[*runtimeres.UnattendedInstallStatus](ctx, c.State(), runtimeres.NewUnattendedInstallStatus().Metadata())
	// Older COSI servers reject unknown types with this specific PermissionDenied
	// response. Do not suppress actual authorization failures on supported types.
	unsupported := status.Code(err) == codes.PermissionDenied &&
		status.Convert(err).Message() == fmt.Sprintf("resource type %q is not supported", runtimeres.UnattendedInstallStatusType)
	if err != nil && !cosistate.IsNotFoundError(err) && !unsupported {
		return fmt.Errorf("reading unattended install status: %w", err)
	}

	if install != nil && install.TypedSpec().Phase != runtimeres.UnattendedInstallPhaseInstalled {
		return fmt.Errorf("waiting for unattended install: phase is %s", install.TypedSpec().Phase)
	}

	cri, err := safe.StateGet[*serviceres.Service](ctx, c.State(), serviceres.NewService("cri").Metadata())
	if err != nil {
		return fmt.Errorf("reading CRI service status: %w", err)
	}

	if spec := cri.TypedSpec(); !spec.Running || !spec.Healthy || spec.Unknown {
		return fmt.Errorf("waiting for CRI containerd to be running and healthy")
	}

	// Neither the running stage nor overall Ready is required: finishing boot
	// can wait for etcd, whose bootstrap depends on this resource completing.
	return nil
}

// upgradeOrigin says which resource operation runs an upgrade. A Create can run before
// the cluster is healthy (before etcd is bootstrapped, or before a CNI is installed), so it
// neither waits for Kubernetes after the reboot nor requires a Ready Kubernetes node to
// drain. Update requires a healthy cluster for both.
type upgradeOrigin int

// The strict mode is the zero value, so an origin that is not set explicitly never gets
// the lenient Create behavior.
const (
	upgradeFromUpdate upgradeOrigin = iota
	upgradeFromCreate
)

// talosMachineUpgrade upgrades the Talos OS to the desired installer image
// by performing: pull → install → drain → reboot → uncordon.
func talosMachineUpgrade(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, state *talosMachineResourceModel, origin upgradeOrigin) error {
	rebootModeStr := strings.ToUpper(state.RebootMode.ValueString())

	containerdInst := &commonapi.ContainerdInstance{
		Driver:    commonapi.ContainerDriver_CRI,
		Namespace: commonapi.ContainerdNamespace_NS_SYSTEM,
	}

	// Pull the installer image into containerd before upgrading.
	// LifecycleService.Upgrade requires the image to already be present in the containerd store.
	// codes.Unimplemented here means the node is Talos < v1.13 — fall back to legacy upgrade.
	pullErr := talosMachinePullImage(ctx, endpoint, node, talosConfig, state.Image.ValueString(), containerdInst)
	if pullErr != nil {
		if st, _ := status.FromError(pullErr); st.Code() == codes.Unimplemented {
			return talosMachineUpgradeLegacy(ctx, endpoint, node, talosConfig, state, rebootModeStr, talosClientOp)
		}

		return fmt.Errorf("pulling installer image: %w", pullErr)
	}

	// LifecycleService (Talos v1.13+): installs without rebooting, then reboot separately.
	if installErr := talosMachineInstallImage(ctx, endpoint, node, talosConfig, state.Image.ValueString(), containerdInst); installErr != nil {
		return fmt.Errorf("installing new OS image: %w", installErr)
	}

	rawKubeconfig := talosMachineRawKubeconfig(state)

	drainTimeout, err := parseDrainTimeout(state.DrainTimeout.ValueString())
	if err != nil {
		return err
	}

	reboot := func(rebootCtx context.Context) error {
		if rebootErr := talosMachineReboot(rebootCtx, endpoint, node, talosConfig, rebootModeStr, origin == upgradeFromUpdate); rebootErr != nil {
			return fmt.Errorf("waiting for node after reboot: %w", rebootErr)
		}

		return nil
	}

	if !state.DrainOnUpgrade.ValueBool() {
		return reboot(ctx)
	}

	// On Create the node may not have joined the cluster yet, for example a control plane node
	// that is upgraded before etcd is bootstrapped, when there is no Kubernetes API server.
	// There is then no Kubernetes node to drain. Talos makes the same check before it drains a
	// node. If it cannot be told, go on as for any other node: the drain, and its errors.
	var nodeJoined bool

	if origin == upgradeFromCreate {
		joined, joinedErr := talosMachineHasJoinedCluster(ctx, endpoint, node, talosConfig)
		if joinedErr != nil {
			tflog.Warn(ctx, "could not tell whether the node has joined the cluster; going on with the drain", map[string]any{"error": joinedErr.Error()})
		}

		skipDrain, mustExist := createDrainDecision(joined, joinedErr)
		if skipDrain {
			tflog.Info(ctx, "the node has not joined the cluster yet; skipping the drain")

			return reboot(ctx)
		}

		nodeJoined = mustExist
	}

	// Resolve the node name before building a Kubernetes client: a node whose machine config
	// sets skipNodeRegistration has no Kubernetes node to drain, so nothing needs one. Talos
	// skips the drain for such a node too.
	k8sNodeName, noNode, err := talosMachineKubernetesNodeName(ctx, endpoint, node, talosConfig)
	if err != nil {
		return err
	}

	if noNode {
		return reboot(ctx)
	}

	cs, err := kubeclientFromRaw([]byte(rawKubeconfig))
	if err != nil {
		return fmt.Errorf("building k8s client for drain: %w", err)
	}

	return talosMachineRunDrained(ctx, cs, k8sNodeName, drainAroundOptions{
		DrainTimeout:      drainTimeout,
		ReadyTimeout:      defaultNodeReadyTimeout,
		NodeMustExist:     nodeJoined,
		NodeAppearTimeout: defaultNodeAppearTimeout,
		OnCreate:          origin == upgradeFromCreate,
	}, reboot)
}

// talosMachineUpgradeIfNeeded checks the running Talos version and, for Image Factory
// images, the active schematic. If either differs from the desired image, it performs:
// pull → install → drain → reboot → uncordon.
// Create does not wait for Kubernetes bootstrap; adoption through Update uses
// the normal update readiness checks.
func talosMachineUpgradeIfNeeded(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, state *talosMachineResourceModel, origin upgradeOrigin) (retErr error) {
	runningImage, err := talosMachineRunningVersion(ctx, endpoint, node, talosConfig, state.Image.ValueString())
	if err != nil {
		return fmt.Errorf("reading running version: %w", err)
	}

	if runningImage != state.Image.ValueString() {
		return talosMachineUpgrade(ctx, endpoint, node, talosConfig, state, origin)
	}

	requestedSchematic, isImageFactoryImage := talosMachineImageFactorySchematic(state.Image.ValueString())
	if !isImageFactoryImage {
		tflog.Info(ctx, "node already runs the planned Talos version, skipping the upgrade", map[string]any{"node": node, "image": state.Image.ValueString()})

		return nil
	}

	runningSchematic, err := talosMachineRunningSchematic(ctx, endpoint, node, talosConfig)
	if err != nil {
		return fmt.Errorf("reading active Image Factory schematic: %w", err)
	}

	if runningSchematic == requestedSchematic {
		tflog.Info(ctx, "node already runs the planned Talos version and schematic, skipping the upgrade", map[string]any{"node": node, "image": state.Image.ValueString()})

		return nil
	}

	return talosMachineUpgrade(ctx, endpoint, node, talosConfig, state, origin)
}

// talosMachineImageFactorySchematic returns the schematic ID embedded in the standard
// Image Factory installer repository layout:
// <registry>/[<platform>-]installer[-secureboot]/<schematic>:<version>.
func talosMachineImageFactorySchematic(imageRef string) (string, bool) {
	if strings.Contains(imageRef, "@") {
		return "", false
	}

	repository := imageRef
	lastSlash := strings.LastIndex(repository, "/")

	if tagStart := strings.LastIndex(repository, ":"); tagStart > lastSlash {
		repository = repository[:tagStart]
	}

	parts := strings.Split(repository, "/")
	if len(parts) < 2 {
		return "", false
	}

	installerRepository := parts[len(parts)-2]
	schematicID := parts[len(parts)-1]
	isFactoryInstaller := installerRepository == "installer" ||
		installerRepository == "installer-secureboot" ||
		strings.HasSuffix(installerRepository, "-installer") ||
		strings.HasSuffix(installerRepository, "-installer-secureboot")

	if schematicID == "" || !isFactoryInstaller {
		return "", false
	}

	return schematicID, true
}

// talosMachineRunningSchematic reads the Image Factory schematic reported by Talos as
// an ExtensionStatus pseudo-extension. A vanilla image has no such status and returns
// an empty ID, which intentionally differs from every requested Factory schematic.
func talosMachineRunningSchematic(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config) (string, error) {
	var schematicID string

	err := talosClientOp(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		items, err := safe.StateListAll[*runtimeres.ExtensionStatus](nodeCtx, c.State())
		if err != nil {
			return err
		}

		for item := range items.All() {
			if item.TypedSpec().Metadata.Name == "schematic" {
				schematicID = item.TypedSpec().Metadata.Version

				break
			}
		}

		return nil
	})
	if err != nil {
		return "", err
	}

	return schematicID, nil
}

// talosMachineVerifyBeforeUpgrade reports whether Update must first check that the
// node does not already run the planned image before upgrading it.
//
// Read cannot refresh the image from the node with write-only credentials or when
// the node is unreachable, so state can lag behind a `talosctl upgrade` done outside
// Terraform. Bumping the manifest to the version the node already runs then shows as
// an image change, and an unconditional upgrade would reboot the node for nothing.
//
// Verification is limited to the cases where it is reliable:
//   - a null prior image (post-import adopt), and
//   - a change of the tag alone. The running version is compared with the planned
//     tag, and for Factory images the active schematic too.
//
// Any other change (a different schematic, registry or repository, or a digest) still
// upgrades unconditionally: the running-schematic check cannot see, for example, a
// switch from a Factory image to a vanilla installer with the same tag.
func talosMachineVerifyBeforeUpgrade(stateImage, planImage types.String) bool {
	if stateImage.IsNull() {
		return true
	}

	state, plan := stateImage.ValueString(), planImage.ValueString()

	if isDigestPinnedImage(state) || isDigestPinnedImage(plan) {
		return false
	}

	stateRepository, planRepository := stripImageTag(state), stripImageTag(plan)

	// Both references must carry a tag, otherwise there is nothing to compare.
	hasTags := stateRepository != state && planRepository != plan

	return hasTags && stateRepository == planRepository
}

// talosMachineUpgradeOnUpdate chooses UpgradeIfNeeded when verifyFirst is set
// (see talosMachineVerifyBeforeUpgrade); every other image change uses an
// unconditional Upgrade so same-tag schematic changes are not skipped.
func talosMachineUpgradeOnUpdate(
	ctx context.Context,
	endpoint, node string,
	talosConfig *clientconfig.Config,
	plan *talosMachineResourceModel,
	verifyFirst bool,
) error {
	if verifyFirst {
		return talosMachineUpgradeIfNeeded(ctx, endpoint, node, talosConfig, plan, upgradeFromUpdate)
	}

	return talosMachineUpgrade(ctx, endpoint, node, talosConfig, plan, upgradeFromUpdate)
}

func talosMachineRunningVersion(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, desiredImage string) (string, error) {
	var runningImage string

	// Retry: after config apply the node may still be rebooting, so we wait for it to come up.
	if err := retry.RetryContext(ctx, 10*time.Minute, func() *retry.RetryError {
		err := talosClientOp(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
			versionResp, err := c.Version(nodeCtx)
			if err != nil {
				return err
			}

			for _, msg := range versionResp.Messages {
				runningImage = talosMachineReconcileRunningImage(desiredImage, msg.Version.Tag)

				break
			}

			return nil
		})
		if err != nil {
			return retry.RetryableError(err)
		}

		return nil
	}); err != nil {
		return "", err
	}

	return runningImage, nil
}

func talosMachinePullImage(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, imageRef string, containerdInst *commonapi.ContainerdInstance) error {
	return talosClientOp(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		stream, err := c.ImageService().Pull(nodeCtx, &machineapi.ImageServicePullRequest{
			Containerd: containerdInst,
			ImageRef:   imageRef,
		})
		if err != nil {
			return err
		}

		for {
			_, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}

			if err != nil {
				return err
			}
		}

		return nil
	})
}

func talosMachineInstallImage(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, imageRef string, containerdInst *commonapi.ContainerdInstance) error {
	return talosClientOp(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		stream, err := c.LifecycleService().Upgrade(nodeCtx, &machineapi.LifecycleServiceUpgradeRequest{
			Containerd: containerdInst,
			Source: &machineapi.InstallArtifactsSource{
				ImageName: imageRef,
			},
		})
		if err != nil {
			return err
		}

		for {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}

			if err != nil {
				return err
			}

			if ec := resp.GetProgress().GetExitCode(); ec != 0 {
				return fmt.Errorf("upgrade exited with code %d", ec)
			}
		}

		return nil
	})
}

// talosMachineKubernetesNodeName resolves the Kubernetes node name of a Talos node. It
// reports noNode when the node has no Kubernetes node at all; see talosMachineDrainNodeName.
func talosMachineKubernetesNodeName(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config) (k8sNodeName string, noNode bool, err error) {
	err = talosClientOp(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		var nameErr error

		k8sNodeName, noNode, nameErr = talosMachineDrainNodeName(nodeCtx, c)

		return nameErr
	})
	if err != nil {
		return "", false, err
	}

	return k8sNodeName, noNode, nil
}

// talosMachineHasJoinedCluster asks the node whether it has joined the cluster; see
// talosMachineKubeletJoined.
func talosMachineHasJoinedCluster(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config) (joined bool, err error) {
	err = talosClientOp(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		var joinedErr error

		joined, joinedErr = talosMachineKubeletJoined(nodeCtx, c)

		return joinedErr
	})

	return joined, err
}

// defaultNodeAppearTimeout is how long a node that has joined the cluster is waited for to
// show up in Kubernetes.
const defaultNodeAppearTimeout = 30 * time.Second

// defaultNodeReadyTimeout bounds how long the uncordon after an upgrade waits for the
// node to report Ready again.
const defaultNodeReadyTimeout = 5 * time.Minute

type drainAroundOptions struct {
	// DrainTimeout caps pod eviction. Zero defers to nodedrain's own default.
	DrainTimeout time.Duration
	// ReadyTimeout bounds the wait for the node to report Ready before it is uncordoned. For a
	// node that is not waited for, it also bounds how long a failed uncordon is retried.
	ReadyTimeout time.Duration
	// FailedDrainRestoreTimeout bounds how long the uncordon of a node whose drain failed is
	// retried. Zero means the default.
	FailedDrainRestoreTimeout time.Duration
	// RetryInterval is the pause between retries: of an uncordon, and of the wait for a node
	// to appear in Kubernetes. Zero means the default.
	RetryInterval time.Duration
	// NodeAppearTimeout is how long a node that must exist is waited for before it is an
	// error: a kubelet registers its Node moments after it gets its client certificate. Zero
	// means no wait.
	NodeAppearTimeout time.Duration
	// NodeMustExist makes a Kubernetes node that is not found an error, instead of a node that
	// has yet to join. Set when Talos reports that the node has joined the cluster. Only used
	// with OnCreate.
	NodeMustExist bool
	// OnCreate marks an upgrade run by Create, which can run before the cluster is healthy
	// (for example before a CNI is installed). A Kubernetes node that does not exist yet is
	// not drained, unless NodeMustExist says it has joined, and a node that was not Ready is
	// drained but not waited for before it is uncordoned: it cannot be expected to report
	// Ready again after the reboot, and it is uncordoned anyway because the scheduler places
	// no pods on a node that is not Ready. Update leaves it off, always drains, and requires
	// the node to be Ready again. NodeMustExist and NodeAppearTimeout only apply with OnCreate.
	OnCreate bool
}

// cleanupTimeout bounds the work that puts a node back to schedulable once the operation's
// own context can no longer be used.
const cleanupTimeout = 30 * time.Second

// failedDrainRestoreTimeout bounds how long the uncordon of a node whose drain failed is
// retried. It has to ride out an API server that restarts, which is what usually makes a drain
// fail, so it is the same budget as the rest of the cleanup.
const failedDrainRestoreTimeout = cleanupTimeout

// noopReport discards the progress reports of the drain helpers.
func noopReport(talosreporter.Update) {}

// talosMachineRunDrained cordons and drains the Kubernetes node, runs action, and then
// uncordons the node again, so the provider does not leave a node cordoned that it cordoned
// itself: a drain that fails part-way uncordons it, and so does a successful upgrade once the
// node is Ready again; on Create a node that was not Ready to begin with is uncordoned
// without waiting for that. A node that does not come back Ready is deliberately left
// cordoned, as a safety net.
// Split out from talosMachineUpgrade so the sequence can be exercised against a fake
// clientset, without a live Talos endpoint.
func talosMachineRunDrained(ctx context.Context, cs kubernetes.Interface, nodeName string, opts drainAroundOptions, action func(context.Context) error) (retErr error) {
	waitReady := true

	if opts.OnCreate {
		node, err := talosMachineGetNode(ctx, cs, nodeName)
		if err != nil {
			return fmt.Errorf("reading node state before drain: %w", err)
		}

		if node == nil && opts.NodeMustExist {
			node, err = waitForNode(ctx, cs, nodeName, opts.NodeAppearTimeout, opts.RetryInterval)
			if err != nil {
				return fmt.Errorf("reading node state before drain: %w", err)
			}
		}

		if node == nil {
			if opts.NodeMustExist {
				return fmt.Errorf("the node has joined the cluster, but Kubernetes has no node named %q: "+
					"its Kubernetes name may differ from the one Talos reports", nodeName)
			}

			tflog.Warn(ctx, "Kubernetes node does not exist yet; skipping drain and uncordon", map[string]any{"k8s_node": nodeName})

			return action(ctx)
		}

		waitReady = nodeIsReady(node)
	}

	if err := talosMachineDrainNode(ctx, cs, nodeName, opts.DrainTimeout); err != nil {
		// The node is cordoned before pods are evicted, so a failed drain leaves it
		// unschedulable. It has not been rebooted, so it is put back at once.
		return errors.Join(fmt.Errorf("draining node: %w", err), talosMachineRestoreAfterFailedDrain(ctx, cs, nodeName, opts))
	}

	defer func() {
		retErr = errors.Join(retErr, talosMachineRestoreAfterAction(ctx, cs, nodeName, opts, waitReady))
	}()

	return action(ctx)
}

// detachedContext returns a context that survives the operation's own cancellation or
// deadline, bounded by timeout, for the cleanup that must still run when the operation has
// ended.
func detachedContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// talosMachineRestoreAfterFailedDrain uncordons a node whose drain failed. It runs on a
// context that survives the operation's own cancellation or deadline, the likeliest reason
// for a drain to fail: on that context the uncordon would fail the same way and leave the
// node cordoned. It is retried briefly, since a drain often fails on a momentary API error
// and the uncordon can meet the same one, but only briefly, because if the API server is
// really down the error should not be delayed for long.
func talosMachineRestoreAfterFailedDrain(ctx context.Context, cs kubernetes.Interface, nodeName string, opts drainAroundOptions) error {
	timeout := opts.FailedDrainRestoreTimeout
	if timeout <= 0 {
		timeout = failedDrainRestoreTimeout
	}

	cleanupCtx, cancel := detachedContext(ctx, timeout)
	defer cancel()

	if err := uncordonWithRetry(cleanupCtx, cs, nodeName, opts.RetryInterval); err != nil {
		return fmt.Errorf("uncordoning node after the failed drain: %w; if the drain got as far as cordoning it, "+
			"run `kubectl uncordon %s` to undo that", err, nodeName)
	}

	return nil
}

// talosMachineRestoreAfterAction uncordons the node after the action (the reboot) ran. With
// waitReady the node must report Ready again first, and the wait follows the operation's own
// context, so a stop request or timeout ends it. A node that does not report Ready, or whose
// operation ended before it did, is left cordoned: the not-ready taint does not cover a node
// that flaps Ready on a bad upgrade, so the cordon is a safety net, and the error says how to
// undo it. Ready is not read once the operation has ended, because the condition stays True
// for a while after a kubelet stops reporting, so it may be the one from before the reboot.
// Without waitReady the node was not Ready to begin with, so the uncordon is retried for a
// while instead, because the reboot returns before the node's own API server is necessarily
// back.
func talosMachineRestoreAfterAction(ctx context.Context, cs kubernetes.Interface, nodeName string, opts drainAroundOptions, waitReady bool) error {
	if waitReady {
		if err := nodedrain.WaitForNodeReady(ctx, cs, nodeName, opts.ReadyTimeout); err != nil {
			return notReadyCordonedError(ctx, nodeName, err)
		}
	}

	// Whether the operation has ended is read once, so the budget and the context below agree.
	operationEnded := ctx.Err() != nil

	retryTimeout := cleanupTimeout
	if !waitReady && !operationEnded {
		retryTimeout = opts.ReadyTimeout
		if retryTimeout <= 0 {
			retryTimeout = cleanupTimeout
		}
	}

	// Retry on the operation's own context while it lasts, so a stop request ends the retry.
	// Once it has ended, on one that survives it.

	var (
		retryCtx context.Context
		cancel   context.CancelFunc
	)

	if operationEnded {
		retryCtx, cancel = detachedContext(ctx, retryTimeout)
	} else {
		retryCtx, cancel = context.WithTimeout(ctx, retryTimeout)
	}

	defer cancel()

	err := uncordonWithRetry(retryCtx, cs, nodeName, opts.RetryInterval)
	if err != nil && !operationEnded && ctx.Err() != nil {
		// The operation ended while the uncordon was running on its context. The node was
		// confirmed Ready or was not waited for, so it is not left cordoned because the
		// deadline landed on this call: the rest of the cleanup budget, on a context that
		// survives it.
		lastCtx, lastCancel := detachedContext(ctx, cleanupTimeout)
		defer lastCancel()

		err = uncordonWithRetry(lastCtx, cs, nodeName, opts.RetryInterval)
	}

	if err != nil {
		return uncordonError(nodeName, err)
	}

	return nil
}

// uncordonError is the error for an uncordon that failed: the node may be left cordoned.
func uncordonError(nodeName string, err error) error {
	return fmt.Errorf("uncordoning node: %w; the node may still be cordoned, run `kubectl uncordon %s` to undo it", err, nodeName)
}

// notReadyCordonedError is the error for a node that was not confirmed Ready after the
// upgrade, which is deliberately left cordoned. Only a wait that ran out says the node may be
// unhealthy; any other failure to read the node is reported as the uncordon failure it is.
func notReadyCordonedError(ctx context.Context, nodeName string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("uncordoning node: the operation ended before the node was confirmed Ready: %w; "+
			"the node is left cordoned, run `kubectl uncordon %s` once it is healthy", ctx.Err(), nodeName)
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("uncordoning node: waiting for node ready: %w; "+
			"the node is left cordoned, run `kubectl uncordon %s` once it is healthy", err, nodeName)
	}

	return uncordonError(nodeName, fmt.Errorf("waiting for node ready: %w", err))
}

// talosMachineGetNode reads the Kubernetes node. A node that does not exist returns nil.
// Any other error, including an unreachable API server, is returned rather than read as
// "nothing to drain", so a node that may be Ready and carrying workloads is never
// rebooted undrained because of it.
func talosMachineGetNode(ctx context.Context, cs kubernetes.Interface, nodeName string) (*corev1.Node, error) {
	node, err := cs.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})

	switch {
	case err == nil:
		return node, nil
	case isNodeNotFound(err, nodeName):
		return nil, nil //nolint:nilnil // a missing node is not an error here
	default:
		return nil, err
	}
}

// isNodeNotFound reports whether the API server answered that this node does not exist. A
// 404 from anything else in the path, such as an ingress or load balancer without a route,
// carries no details about the node and is not a missing node.
func isNodeNotFound(err error, nodeName string) bool {
	var apiStatus apierrors.APIStatus

	if !apierrors.IsNotFound(err) || !errors.As(err, &apiStatus) {
		return false
	}

	details := apiStatus.Status().Details

	return details != nil && details.Kind == "nodes" && details.Name == nodeName
}

// waitForNode reads the node until it exists or timeout passes, and returns nil if it never
// does. It reads at least once, again at the deadline, and a zero timeout does not wait.
func waitForNode(ctx context.Context, cs kubernetes.Interface, nodeName string, timeout, interval time.Duration) (*corev1.Node, error) {
	if interval <= 0 {
		interval = defaultRetryInterval
	}

	deadline := time.Now().Add(timeout)

	for {
		node, err := talosMachineGetNode(ctx, cs, nodeName)
		if err != nil || node != nil {
			return node, err
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, nil //nolint:nilnil // the node did not appear; the caller reports it
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(interval, remaining)):
		}
	}
}

func nodeIsReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}

	return false
}

// talosMachineDrainNode cordons and drains a single Kubernetes node, capping pod
// eviction at drainTimeout. A zero drainTimeout defers to nodedrain's own 5m default.
// Split out so it can be exercised directly against a fake clientset, without a live
// Talos endpoint to resolve the Kubernetes node name.
func talosMachineDrainNode(ctx context.Context, cs kubernetes.Interface, nodeName string, drainTimeout time.Duration) error {
	return nodedrain.CordonAndDrain(ctx, cs, nodeName, nodedrain.Options{DrainTimeout: drainTimeout}, noopReport)
}

// parseDrainTimeout parses the drain_timeout attribute into a duration. The schema's
// goDurationValid and positiveDurationValid validators already guarantee a well-formed,
// positive value reaches here in normal use; this only guards a model built outside
// req.Config.Get (e.g. directly in a test) from silently reverting to nodedrain's
// hardcoded 5m default instead of surfacing the mistake.
func parseDrainTimeout(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("parsing drain_timeout %q: %w", raw, err)
	}

	return d, nil
}

// defaultRetryInterval is the pause between retries of an uncordon, and of the wait for a
// node to appear in Kubernetes.
const defaultRetryInterval = 2 * time.Second

// uncordonWithRetry uncordons the node, retrying on errors that may pass until ctx ends, or
// until cleanupTimeout if ctx has no deadline.
// The reboot returns before the node's own API server is necessarily back, so a single
// refused connection would otherwise fail the apply and leave the node cordoned.
func uncordonWithRetry(ctx context.Context, cs kubernetes.Interface, nodeName string, interval time.Duration) error {
	if interval <= 0 {
		interval = defaultRetryInterval
	}

	// A context without a deadline would retry a persistent error for ever.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
	}

	for {
		err := nodedrain.Uncordon(ctx, cs, nodeName, noopReport)
		if err == nil || !uncordonMayPass(err) {
			return err
		}

		select {
		case <-ctx.Done():
			return err
		case <-time.After(interval):
		}
	}
}

// uncordonMayPass reports whether a failed uncordon is worth retrying: only an error that
// may pass, such as a refused or reset connection, a timeout or a server that is not ready.
// A permanent refusal or a bad request fails at once.
func uncordonMayPass(err error) bool {
	return gokubernetes.IsRetryableError(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsTooManyRequests(err)
}

// talosMachineRawKubeconfig returns kubeconfig_wo, falling back to kubeconfig.
func talosMachineRawKubeconfig(state *talosMachineResourceModel) string {
	if raw := state.KubeconfigWO.ValueString(); raw != "" {
		return raw
	}

	return state.Kubeconfig.ValueString()
}

func kubeclientFromRaw(kubeconfigBytes []byte) (kubernetes.Interface, error) {
	config, err := clientcmd.NewClientConfigFromBytes(kubeconfigBytes)
	if err != nil {
		return nil, fmt.Errorf("parsing kubeconfig: %w", err)
	}

	restConfig, err := config.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("building REST config: %w", err)
	}

	cs, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("creating k8s clientset: %w", err)
	}

	return cs, nil
}

func talosMachineReboot(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, rebootModeStr string, waitForKubernetes bool) error {
	rebootModeVal, ok := machineapi.RebootRequest_Mode_value[rebootModeStr]
	if !ok {
		rebootModeVal = int32(machineapi.RebootRequest_DEFAULT)
	}

	rebootMode := machineapi.RebootRequest_Mode(rebootModeVal)

	if !waitForKubernetes {
		return talosMachineRebootBeforeBootstrap(ctx, endpoint, node, talosConfig, rebootMode, talosClientOp)
	}

	return action.NewTracker(
		newTalosClientFactory(talosConfig, endpoint, []string{node}),
		action.MachineReadyEventFn,
		func(rebootCtx context.Context, c *client.Client) (string, error) {
			resp, err := c.RebootWithResponse(rebootCtx, client.WithRebootMode(rebootMode))
			if err != nil {
				return "", err
			}

			if len(resp.GetMessages()) == 0 {
				return "", errors.New("no messages returned from reboot")
			}

			return resp.GetMessages()[0].GetActorId(), nil
		},
		action.WithPostCheck(action.BootIDChangedPostCheckFn),
		action.WithTimeout(15*time.Minute),
	).Run(ctx)
}

// Create can precede etcd bootstrap, so Kubernetes readiness cannot gate its
// reboot. Poll boot ID and CRI directly: shutdown events can be lost on reconnect.
// Restricted roles that cannot read boot ID fall back to checking API readiness.
func talosMachineRebootBeforeBootstrap(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, rebootMode machineapi.RebootRequest_Mode, op clientOpFunc) error {
	preBootID, err := talosMachineBootID(ctx, endpoint, node, talosConfig, op)
	if err != nil {
		if status.Code(err) != codes.PermissionDenied {
			return fmt.Errorf("reading boot ID before reboot: %w", err)
		}

		tflog.Warn(ctx, "could not read boot ID before reboot; falling back to API readiness", map[string]any{"error": err.Error()})
	}

	if err := op(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		return c.Reboot(nodeCtx, client.WithRebootMode(rebootMode))
	}); err != nil {
		return fmt.Errorf("requesting reboot: %w", err)
	}

	return retry.RetryContext(ctx, 15*time.Minute, func() *retry.RetryError {
		attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		if preBootID != "" {
			bootID, err := talosMachineBootID(attemptCtx, endpoint, node, talosConfig, op)
			switch {
			case status.Code(err) == codes.PermissionDenied:
				tflog.Warn(ctx, "could not read boot ID after reboot; falling back to API readiness", map[string]any{"error": err.Error()})

				preBootID = ""
			case err != nil:
				return retry.RetryableError(err)
			case bootID == preBootID:
				return retry.RetryableError(errors.New("waiting for boot ID to change"))
			}
		}

		if err := op(attemptCtx, endpoint, node, talosConfig, talosMachineCheckBootReadyOrVersion); err != nil {
			return talosMachineBootRetryError(err)
		}

		return nil
	})
}

// talosMachineBootID reads the node's boot ID, which the kernel regenerates on every boot.
// Used to detect that a node has actually rebooted, the same signal
// action.BootIDChangedPostCheckFn uses for the reboot and v1.13+ upgrade paths.
func talosMachineBootID(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, op clientOpFunc) (string, error) {
	var bootID string

	if err := op(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		reader, err := c.Read(nodeCtx, "/proc/sys/kernel/random/boot_id")
		if err != nil {
			return err
		}

		defer reader.Close() //nolint:errcheck

		body, err := io.ReadAll(reader)
		if err != nil {
			return err
		}

		bootID = strings.TrimSpace(string(body))

		return nil
	}); err != nil {
		return "", err
	}

	if bootID == "" {
		return "", errors.New("node returned an empty boot ID")
	}

	return bootID, nil
}

// talosMachineUpgradeLegacy handles Talos < 1.13 nodes where LifecycleService is not available.
// MachineService.Upgrade combines install + reboot atomically. drain_on_upgrade is not applied
// here — talosctl upgrade does not drain on the legacy path either.
func talosMachineUpgradeLegacy(ctx context.Context, endpoint, node string, talosConfig *clientconfig.Config, state *talosMachineResourceModel, rebootModeStr string, op clientOpFunc) error {
	upgradeRebootModeVal, ok := machineapi.UpgradeRequest_RebootMode_value[rebootModeStr]
	if !ok {
		upgradeRebootModeVal = int32(machineapi.UpgradeRequest_DEFAULT)
	}

	upgradeRebootMode := machineapi.UpgradeRequest_RebootMode(upgradeRebootModeVal)

	// An upgrade always reboots, so a changed boot ID is what marks it complete. The
	// running Talos version cannot be used: the image can change without the version
	// changing (a new Image Factory schematic at the same tag), and replaceImageTag
	// rebuilds the "running" image from the desired one, so it compared equal on the first
	// poll and reported success before the upgrade had done anything. See issue #377.
	// A node that cannot report its boot ID (older node, restricted role) falls back to
	// waiting for the upgrade RPC itself to return.
	preBootID, bootIDErr := talosMachineBootID(ctx, endpoint, node, talosConfig, op)
	if bootIDErr != nil {
		tflog.Warn(ctx, "could not read boot ID before upgrade; waiting for the upgrade RPC to return instead", map[string]any{
			"error": bootIDErr.Error(),
		})
	}

	// On Talos < v1.13, UpgradeWithOptions holds the gRPC connection open for the entire
	// download+install duration (~30–45 min). The action.Tracker pattern can't be used here
	// because the action function doesn't return until done, causing RST_STREAM timeouts.
	// Instead, fire the RPC in a goroutine and independently poll for the reboot.
	// The channel carries the first non-nil error so the poll loop can abort early if the
	// RPC fails before the node even reboots (bad image ref, auth failure, etc.).
	rpcErrCh := make(chan error, 1)

	go func() {
		err := op(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
			opts := []client.UpgradeOption{
				client.WithUpgradeImage(state.Image.ValueString()),
				client.WithUpgradeRebootMode(upgradeRebootMode),
			}

			_, err := c.UpgradeWithOptions(nodeCtx, opts...) //nolint:staticcheck

			return err
		})
		rpcErrCh <- err
	}()

	var rpcDone bool

	if err := retry.RetryContext(ctx, 60*time.Minute, func() *retry.RetryError {
		// Abort early if the upgrade RPC itself failed (e.g. bad image, auth error).
		select {
		case rpcErr := <-rpcErrCh:
			if rpcErr != nil {
				return retry.NonRetryableError(fmt.Errorf("upgrade RPC failed: %w", rpcErr))
			}

			rpcDone = true
		default:
		}

		if preBootID == "" {
			if rpcDone {
				return nil
			}

			return retry.RetryableError(fmt.Errorf("waiting for the upgrade to %s to finish", state.Image.ValueString()))
		}

		currentBootID, err := talosMachineBootID(ctx, endpoint, node, talosConfig, op)
		if err != nil {
			return retry.RetryableError(err)
		}

		if currentBootID == preBootID {
			return retry.RetryableError(fmt.Errorf("node has not rebooted into %s yet", state.Image.ValueString()))
		}

		return nil
	}); err != nil {
		return fmt.Errorf("waiting for node after upgrade: %w", err)
	}

	return nil
}

// replaceImageTag replaces the tag portion of an image reference.
// "ghcr.io/siderolabs/installer:v1.8.0" + "v1.9.0" → "ghcr.io/siderolabs/installer:v1.9.0".
// Digest-pinned references ("repo@sha256:<hex>") already fully identify the image and
// have no tag component to replace, so they are returned unchanged — otherwise the
// last ':' found belongs to the digest's "sha256:" prefix, corrupting it.
func replaceImageTag(imageRef, newTag string) string {
	if isDigestPinnedImage(imageRef) {
		return imageRef
	}

	// The tag separator is only the last ':' if it comes after the last '/' —
	// otherwise it's a registry host:port, e.g. "registry.example.com:5000/repo".
	if idx := strings.LastIndex(imageRef, ":"); idx > strings.LastIndex(imageRef, "/") {
		return imageRef[:idx+1] + newTag
	}

	return imageRef + ":" + newTag
}

// talosMachineReconcileRunningImage returns the image reference to compare against
// desiredImage when deciding whether a node already runs the desired install, given
// the version tag reported by that node. Digest-pinned images have no tag component
// to compare against the reported version, so there is no reliable way to tell
// whether the node already runs the desired image. Returning "" guarantees it never
// matches desiredImage, so the caller installs it rather than silently skipping a
// node that was never actually reconciled.
func talosMachineReconcileRunningImage(desiredImage, reportedTag string) string {
	if isDigestPinnedImage(desiredImage) {
		return ""
	}

	return replaceImageTag(desiredImage, reportedTag)
}

// talosMachineLiveConfigHash reads the active machine config from COSI and returns
// the same normalized hash ModifyPlan / Update use for drift detection.
func talosMachineLiveConfigHash(
	ctx context.Context,
	endpoint, node string,
	talosConfig *clientconfig.Config,
	suppressK8sDrift bool,
) (string, error) {
	var cfgHash string

	if err := talosClientOp(ctx, endpoint, node, talosConfig, func(nodeCtx context.Context, c *client.Client) error {
		cfg, err := safe.StateGet[*configresource.MachineConfig](
			nodeCtx,
			c.State(),
			cosiresource.NewMetadata(
				configresource.NamespaceName,
				configresource.MachineConfigType,
				configresource.ActiveID,
				cosiresource.VersionUndefined,
			),
		)
		if err != nil {
			return err
		}

		yamlBytes, err := cfg.Provider().Bytes()
		if err != nil {
			return err
		}

		// Both Read (COSI bytes) and ModifyPlan (provider-rendered bytes) go
		// through computeConfigHash's yaml.Marshal normalization, so key
		// ordering is consistent on both sides. The two byte sources are
		// semantically identical as long as Talos does not inject extra default
		// fields when serializing — which is the case for configs written by
		// this provider.
		hash, stripped := computeConfigHash(yamlBytes, suppressK8sDrift)
		if !stripped {
			tflog.Warn(nodeCtx, "computeConfigHash: failed to normalize config; hash covers raw config bytes")
		}

		cfgHash = hash

		return nil
	}); err != nil {
		return "", err
	}

	return cfgHash, nil
}

// talosMachineConfigBaselineHash returns the hash Update should compare against.
// Post-import adopt (empty state hash + null prior image) requires a live COSI
// read and errors if unavailable. Other empty-hash cases keep prior behavior:
// empty baseline so desired config is applied.
func talosMachineConfigBaselineHash(
	ctx context.Context,
	endpoint, node string,
	talosConfig *clientconfig.Config,
	stateHash string,
	suppressK8sDrift bool,
	postImportAdopt bool,
) (string, error) {
	if stateHash != "" || !postImportAdopt {
		return stateHash, nil
	}

	liveHash, err := talosMachineLiveConfigHash(ctx, endpoint, node, talosConfig, suppressK8sDrift)
	if err != nil {
		return "", fmt.Errorf("state has no machine_configuration_hash; refused to apply without comparing to the node: %w", err)
	}

	return liveHash, nil
}

// resolveTalosMachineClientConfig builds the Talos client config from either the
// write-only or regular client_configuration attribute. It also returns the resolved
// ObjectValue so callers can persist it in state.ClientConfiguration for Read().
func resolveTalosMachineClientConfig(ctx context.Context, state *talosMachineResourceModel) (*clientconfig.Config, basetypes.ObjectValue, error) {
	var clientObj basetypes.ObjectValue

	switch {
	case !state.ClientConfigurationWO.IsNull() && !state.ClientConfigurationWO.IsUnknown():
		clientObj = state.ClientConfigurationWO
	case !state.ClientConfiguration.IsNull():
		clientObj = state.ClientConfiguration
	default:
		return nil, basetypes.ObjectValue{}, errors.New("no client configuration available")
	}

	ca, cert, key, errMsg, ok := getClientConfigurationValues(ctx, clientObj)
	if !ok {
		return nil, basetypes.ObjectValue{}, errors.New(errMsg)
	}

	talosConfig, err := talosClientTFConfigToTalosClientConfig("dynamic", ca, cert, key)
	if err != nil {
		return nil, basetypes.ObjectValue{}, err
	}

	return talosConfig, clientObj, nil
}

// resolveMachineConfigBytesFromModel returns the raw YAML bytes from machine_configuration_wo
// (preferred) or machine_configuration.
func resolveMachineConfigBytesFromModel(state *talosMachineResourceModel) []byte {
	if !state.MachineConfigurationWO.IsNull() && !state.MachineConfigurationWO.IsUnknown() {
		return []byte(state.MachineConfigurationWO.ValueString())
	}

	if !state.MachineConfiguration.IsNull() && !state.MachineConfiguration.IsUnknown() {
		return []byte(state.MachineConfiguration.ValueString())
	}

	return nil
}

// talosMachineEffectiveEndpoint returns the endpoint, defaulting to node.
func talosMachineEffectiveEndpoint(state *talosMachineResourceModel) string {
	if !state.Endpoint.IsNull() && !state.Endpoint.IsUnknown() && state.Endpoint.ValueString() != "" {
		return state.Endpoint.ValueString()
	}

	return state.Node.ValueString()
}

// computeConfigHash returns the drift-detection hash for cfgBytes.
// When suppressK8sDrift is true (ignore_kubernetes_upgrade_drift), the
// upgrade-k8s-managed image tags are stripped before hashing so that a
// kubernetes_version bump does not trigger a machine-config re-apply.
func computeConfigHash(cfgBytes []byte, suppressK8sDrift bool) (string, bool) {
	if suppressK8sDrift {
		return K8sManagedConfigHash(cfgBytes)
	}

	return NormalizedConfigHash(cfgBytes)
}
