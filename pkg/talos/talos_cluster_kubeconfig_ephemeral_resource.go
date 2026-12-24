// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"context"
	stdlibx509 "crypto/x509"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/siderolabs/crypto/x509"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var _ ephemeral.EphemeralResource = &talosClusterKubeConfigEphemeralResource{}

type talosClusterKubeConfigEphemeralResource struct{}

type talosClusterKubeConfigEphemeralResourceModel struct {
	MachineSecrets                machineSecrets                `tfsdk:"machine_secrets"`
	ClusterName                   types.String                  `tfsdk:"cluster_name"`
	Endpoint                      types.String                  `tfsdk:"endpoint"`
	NotBefore                     types.String                  `tfsdk:"not_before"`
	CrtTTL                        types.String                  `tfsdk:"crt_ttl"`
	KubeConfigRaw                 types.String                  `tfsdk:"kubeconfig_raw"`
	KubernetesClientConfiguration kubernetesClientConfiguration `tfsdk:"kubernetes_client_configuration"`
}

// NewTalosClusterKubeConfigEphemeralResource implements the ephemeral.EphemeralResource interface.
func NewTalosClusterKubeConfigEphemeralResource() ephemeral.EphemeralResource {
	return &talosClusterKubeConfigEphemeralResource{}
}

func (r *talosClusterKubeConfigEphemeralResource) Metadata(_ context.Context, req ephemeral.MetadataRequest, resp *ephemeral.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cluster_kubeconfig"
}

func (r *talosClusterKubeConfigEphemeralResource) Schema(_ context.Context, _ ephemeral.SchemaRequest, resp *ephemeral.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Generate a kubeconfig for a Talos cluster from machine secrets. " +
			"This is an ephemeral resource that does not persist secrets in Terraform state. " +
			"A new admin client certificate and key are generated on every open, so kubeconfig_raw changes every time: " +
			"to store it in another resource, use a write-only argument of that resource.",
		Attributes: map[string]schema.Attribute{
			"machine_secrets": machineSecretsSchemaAttribute(),
			"cluster_name": schema.StringAttribute{
				Required:    true,
				Description: "The name of the cluster; embedded in the kubeconfig context and cluster names",
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
				},
			},
			"endpoint": schema.StringAttribute{
				Required:    true,
				Description: "The Kubernetes API server URL to embed in the kubeconfig (e.g. https://1.2.3.4:6443)",
			},
			"not_before": schema.StringAttribute{
				Optional: true,
				Description: "RFC3339 timestamp to use as the NotBefore field of the generated admin client certificate. " +
					"When set, the certificate validity starts at this time and ends at not_before + crt_ttl. " +
					"When omitted, the certificate uses the K8s CA's own NotBefore/NotAfter timestamps.",
				Validators: []validator.String{
					rfc3339Valid(),
				},
			},
			"crt_ttl": schema.StringAttribute{
				Optional: true,
				Description: "The lifetime of the generated admin client certificate as a Go duration string " +
					"(e.g. \"8760h\" for 1 year, \"87600h\" for 10 years). Defaults to \"87600h\" (10 years). " +
					"Only used when not_before is set; when not_before is omitted the cert uses the K8s CA's NotAfter directly.",
				Validators: []validator.String{
					goDurationValid(),
				},
			},
			"kubeconfig_raw": schema.StringAttribute{
				Computed:    true,
				Description: "The raw kubeconfig",
				Sensitive:   true,
			},
			"kubernetes_client_configuration": schema.SingleNestedAttribute{
				Attributes: map[string]schema.Attribute{
					"host": schema.StringAttribute{
						Computed:    true,
						Description: "The kubernetes host",
					},
					"ca_certificate": schema.StringAttribute{
						Computed:    true,
						Description: "The kubernetes CA certificate",
					},
					"client_certificate": schema.StringAttribute{
						Computed:    true,
						Description: "The kubernetes client certificate",
					},
					"client_key": schema.StringAttribute{
						Computed:    true,
						Sensitive:   true,
						Description: "The kubernetes client key",
					},
				},
				Computed:    true,
				Description: "The kubernetes client configuration",
			},
		},
	}
}

func (r *talosClusterKubeConfigEphemeralResource) Open(ctx context.Context, req ephemeral.OpenRequest, resp *ephemeral.OpenResponse) {
	var obj types.Object

	diags := req.Config.Get(ctx, &obj)
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	var config talosClusterKubeConfigEphemeralResourceModel

	diags = obj.As(ctx, &config, basetypes.ObjectAsOptions{
		UnhandledNullAsEmpty:    true,
		UnhandledUnknownAsEmpty: true,
	})
	resp.Diagnostics.Append(diags...)

	if resp.Diagnostics.HasError() {
		return
	}

	secretsBundle, err := machineSecretsToSecretsBundle(talosMachineSecretsResourceModelV1{
		MachineSecrets: config.MachineSecrets,
	})
	if err != nil {
		resp.Diagnostics.AddError("failed to convert machine secrets to secrets bundle", err.Error())

		return
	}

	notBefore, notAfter, tsErr := resolveClientConfigTimestamps(config.NotBefore.ValueString(), config.CrtTTL.ValueString(), secretsBundle.Certs.K8s.Crt)
	if tsErr != nil {
		resp.Diagnostics.AddError(tsErr.summary, tsErr.detail)

		return
	}

	kc, err := GenerateKubeconfig(secretsBundle, config.ClusterName.ValueString(), config.Endpoint.ValueString(), notBefore, notAfter)
	if err != nil {
		resp.Diagnostics.AddError("failed to generate kubeconfig", err.Error())

		return
	}

	result := talosClusterKubeConfigEphemeralResourceModel{
		MachineSecrets: config.MachineSecrets,
		ClusterName:    config.ClusterName,
		Endpoint:       config.Endpoint,
		NotBefore:      config.NotBefore,
		CrtTTL:         config.CrtTTL,
		KubeConfigRaw:  basetypes.NewStringValue(kc.Raw),
		KubernetesClientConfiguration: kubernetesClientConfiguration{
			Host:              basetypes.NewStringValue(config.Endpoint.ValueString()),
			CACertificate:     basetypes.NewStringValue(bytesToBase64(secretsBundle.Certs.K8s.Crt)),
			ClientCertificate: basetypes.NewStringValue(bytesToBase64(kc.ClientCertPEM)),
			ClientKey:         basetypes.NewStringValue(bytesToBase64(kc.ClientKeyPEM)),
		},
	}

	diags = resp.Result.Set(ctx, &result)
	resp.Diagnostics.Append(diags...)
}

// KubeconfigResult holds the generated kubeconfig and its components.
type KubeconfigResult struct {
	Raw           string // Full kubeconfig YAML
	ClientCertPEM []byte // PEM-encoded admin client certificate
	ClientKeyPEM  []byte // PEM-encoded admin client private key
}

// GenerateKubeconfig generates a kubeconfig from the provided secrets bundle, with an admin client certificate
// valid from notBefore to notAfter.
//
// The certificate is issued like Talos does for talosctl kubeconfig (kubeconfig.Generate, which can't take the
// validity period): with siderolabs/crypto, so the key type of the certificate always follows the Kubernetes CA
// (e.g. ECDSA P-256 or P-384, ML-DSA), and the key and signature use fresh randomness.
func GenerateKubeconfig(bundle *secrets.Bundle, clusterName, endpoint string, notBefore, notAfter time.Time) (*KubeconfigResult, error) {
	k8sCA, err := x509.NewCertificateAuthorityFromCertificateAndKey(bundle.Certs.K8s)
	if err != nil {
		return nil, fmt.Errorf("error parsing K8s CA: %w", err)
	}

	clientCert, err := x509.NewKeyPair(
		k8sCA,
		x509.CommonName("admin"),
		x509.Organization("system:masters"),
		x509.NotBefore(notBefore),
		x509.NotAfter(notAfter),
		x509.KeyUsage(stdlibx509.KeyUsageDigitalSignature|stdlibx509.KeyUsageKeyEncipherment),
		x509.ExtKeyUsage([]stdlibx509.ExtKeyUsage{
			stdlibx509.ExtKeyUsageClientAuth,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("error generating admin client certificate: %w", err)
	}

	clientCertPEM := clientCert.CrtPEM
	clientKeyPEM := clientCert.KeyPEM

	// Assemble kubeconfig.
	cfg := clientcmdapi.Config{
		APIVersion: "v1",
		Kind:       "Config",
		Clusters: map[string]*clientcmdapi.Cluster{
			clusterName: {
				Server:                   endpoint,
				CertificateAuthorityData: bundle.Certs.K8s.Crt,
			},
		},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			"admin@" + clusterName: {
				ClientCertificateData: clientCertPEM,
				ClientKeyData:         clientKeyPEM,
			},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"admin@" + clusterName: {
				Cluster:   clusterName,
				Namespace: "default",
				AuthInfo:  "admin@" + clusterName,
			},
		},
		CurrentContext: "admin@" + clusterName,
	}

	marshaled, err := clientcmd.Write(cfg)
	if err != nil {
		return nil, fmt.Errorf("error marshaling kubeconfig: %w", err)
	}

	return &KubeconfigResult{
		Raw:           string(marshaled),
		ClientCertPEM: clientCertPEM,
		ClientKeyPEM:  clientKeyPEM,
	}, nil
}
