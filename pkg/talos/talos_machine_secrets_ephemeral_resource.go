// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/gendata"
	"golang.org/x/mod/semver"
)

var (
	_ ephemeral.EphemeralResource                   = &talosMachineSecretsEphemeralResource{}
	_ ephemeral.EphemeralResourceWithValidateConfig = &talosMachineSecretsEphemeralResource{}
)

type talosMachineSecretsEphemeralResource struct{}

type talosMachineSecretsEphemeralResourceModel struct {
	TalosVersion        types.String        `tfsdk:"talos_version"`
	MachineSecrets      machineSecrets      `tfsdk:"machine_secrets"`
	ClientConfiguration clientConfiguration `tfsdk:"client_configuration"`
	PostQuantum         types.Bool          `tfsdk:"post_quantum"`
}

// NewTalosMachineSecretsEphemeralResource implements the ephemeral.EphemeralResource interface.
func NewTalosMachineSecretsEphemeralResource() ephemeral.EphemeralResource {
	return &talosMachineSecretsEphemeralResource{}
}

func (r *talosMachineSecretsEphemeralResource) Metadata(_ context.Context, req ephemeral.MetadataRequest, resp *ephemeral.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_machine_secrets"
}

func (r *talosMachineSecretsEphemeralResource) Schema(_ context.Context, _ ephemeral.SchemaRequest, resp *ephemeral.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Generate machine secrets for Talos cluster. This is an ephemeral resource that does not persist secrets in Terraform state.",
		Attributes: map[string]schema.Attribute{
			"talos_version": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "The Talos version contract used to generate the secrets. Example values: `v1.12`, `v1.12.1`, `1.12`, `1.12.1`",
				Validators: []validator.String{
					talosVersionValid(),
				},
			},
			"post_quantum": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Experimental: whether the Talos API certificate authority is post-quantum (ML-DSA). " +
					"When `true`, a post-quantum CA is generated, which requires `talos_version` v1.15 or newer. " +
					"When `false`, a classic CA is generated. When unset, the Talos default is used (currently a classic CA). " +
					"The result holds the type of the generated CA. " +
					"The Kubernetes and etcd CAs are not affected, as they do not support ML-DSA.",
			},
			"machine_secrets": machineSecretsOutputSchemaAttribute(),
			"client_configuration": schema.SingleNestedAttribute{
				Attributes: map[string]schema.Attribute{
					"ca_certificate": schema.StringAttribute{
						Computed:    true,
						Description: "The client CA certificate",
					},
					"client_certificate": schema.StringAttribute{
						Computed:    true,
						Description: "The client certificate",
					},
					"client_key": schema.StringAttribute{
						Computed:    true,
						Sensitive:   true,
						Description: "The client key",
					},
				},
				Computed:    true,
				Description: "The generated client configuration data",
			},
		},
	}
}

func (r *talosMachineSecretsEphemeralResource) ValidateConfig(ctx context.Context, req ephemeral.ValidateConfigRequest, resp *ephemeral.ValidateConfigResponse) {
	var (
		postQuantum  types.Bool
		talosVersion types.String
	)

	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("post_quantum"), &postQuantum)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("talos_version"), &talosVersion)...)

	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(validatePostQuantumTalosVersion(postQuantum, talosVersion)...)
}

func (r *talosMachineSecretsEphemeralResource) Open(ctx context.Context, req ephemeral.OpenRequest, resp *ephemeral.OpenResponse) {
	var obj types.Object

	diags := req.Config.Get(ctx, &obj)
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	var config talosMachineSecretsEphemeralResourceModel

	diags = obj.As(ctx, &config, basetypes.ObjectAsOptions{
		UnhandledNullAsEmpty:    true,
		UnhandledUnknownAsEmpty: true,
	})
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Apply defaults for talos_version if not set, matching the regular resource's
	// plan modifier behavior which uses the compiled-in Talos version
	talosVersion := config.TalosVersion.ValueString()
	if talosVersion == "" {
		talosVersion = semver.MajorMinor(gendata.VersionTag)
	}

	versionContract, err := validateVersionContract(talosVersion)
	if err != nil {
		resp.Diagnostics.AddError(
			"failed to validate talos version",
			err.Error(),
		)

		return
	}

	// Generate secrets
	secretsBundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), versionContract, postQuantumBundleOptions(config.PostQuantum)...)
	if err != nil {
		resp.Diagnostics.AddError(
			"failed to generate secrets bundle",
			err.Error(),
		)

		return
	}

	// Convert to model
	temp, err := secretsBundleTomachineSecrets(secretsBundle)
	if err != nil {
		resp.Diagnostics.AddError("failed to convert secrets bundle to machine secrets", err.Error())

		return
	}

	// Build the ephemeral model (without ID field)
	result := talosMachineSecretsEphemeralResourceModel{
		TalosVersion:        types.StringValue(talosVersion),
		PostQuantum:         temp.PostQuantum, // the type of the generated Talos API CA
		MachineSecrets:      temp.MachineSecrets,
		ClientConfiguration: temp.ClientConfiguration,
	}

	// Set result - ephemeral resources use Result instead of State
	diags = resp.Result.Set(ctx, &result)
	resp.Diagnostics.Append(diags...)
}
