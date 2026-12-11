// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	stdlibx509 "crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/siderolabs/crypto/x509"
	sideronet "github.com/siderolabs/net"
	"github.com/siderolabs/talos/cmd/talosctl/pkg/talos/action"
	"github.com/siderolabs/talos/pkg/images"
	"github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/bundle"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"golang.org/x/crypto/hkdf"
)

type machineConfigGenerateOptions struct {
	machineSecrets    *secrets.Bundle
	clusterName       string
	clusterEndpoint   string
	kubernetesVersion string
	talosVersion      string
	configPatches     []string
	machineType       machine.Type
	docsEnabled       bool
	examplesEnabled   bool
	// components left out of the generated configuration (`components` attribute)
	disableKubernetes bool
	disableEtcd       bool
}

const (
	componentsDescription = "Talos components to include in the generated machine configuration (experimental in Talos). " +
		"Disabling both `kubernetes` and `etcd` generates a configuration for nodes that only run Talos containers (`ContainerConfig`). " +
		"Kubernetes requires etcd. Disabling Kubernetes requires `talos_version` v1.14 or later. " +
		"`config_patches` are applied as is and can add Kubernetes or etcd configuration back"
	componentsKubernetesDescription = "Whether to generate the Kubernetes configuration. Without it, `cluster_name` and `cluster_endpoint` " +
		"are still required by the schema but are not written to the generated configuration, and `kubernetes_version` has no effect. " +
		"A `worker` configuration still contains the bootstrap token (`cluster.token`). Defaults to true"
	componentsEtcdDescription = "Whether to generate the etcd configuration (control plane only, workers never run etcd). " +
		"Can only be disabled together with `kubernetes`. Defaults to true"
)

// machineConfigurationComponents is the `components` attribute of talos_machine_configuration.
// A null object or attribute means enabled.
type machineConfigurationComponents struct {
	Kubernetes types.Bool `tfsdk:"kubernetes"`
	Etcd       types.Bool `tfsdk:"etcd"`
}

func (c *machineConfigurationComponents) kubernetesDisabled() bool {
	return c != nil && !c.Kubernetes.IsNull() && !c.Kubernetes.IsUnknown() && !c.Kubernetes.ValueBool()
}

func (c *machineConfigurationComponents) etcdDisabled() bool {
	return c != nil && !c.Etcd.IsNull() && !c.Etcd.IsUnknown() && !c.Etcd.ValueBool()
}

// validateComponents checks a components combination against the version contract.
func validateComponents(disableKubernetes, disableEtcd bool, versionContract *config.VersionContract, talosVersion string) error {
	if err := validateComponentsCombination(disableKubernetes, disableEtcd); err != nil {
		return err
	}

	return validateComponentsContract(disableKubernetes, versionContract, talosVersion)
}

// validateComponentsCombination checks the rules that don't depend on the Talos version.
func validateComponentsCombination(disableKubernetes, disableEtcd bool) error {
	if disableEtcd && !disableKubernetes {
		return fmt.Errorf("kubernetes requires etcd: disable kubernetes as well, or keep etcd enabled")
	}

	return nil
}

// validateComponentsContract checks the components against the version contract.
func validateComponentsContract(disableKubernetes bool, versionContract *config.VersionContract, talosVersion string) error {
	// Before v1.14 the Kubernetes configuration is generated inline in the v1alpha1 document,
	// and the version contract only drops etcd and the bootstrap token there.
	if disableKubernetes && !versionContract.MultidocKubernetesConfigSupported() {
		return fmt.Errorf("disabling kubernetes requires talos_version v1.14 or later, got %q", talosVersion)
	}

	return nil
}

func (m *machineConfigGenerateOptions) generate() (string, error) {
	genOptions := make([]generate.Option, 0)

	// default gen options
	genOptions = append(genOptions,
		generate.WithClusterDiscovery(true),
		generate.WithDNSDomain(constants.DefaultDNSDomain),
		generate.WithInstallDisk("/dev/sda"),
		generate.WithInstallImage(GenerateInstallerImage()),
		generate.WithSecretsBundle(m.machineSecrets),
	)

	versionContract, err := validateVersionContract(m.talosVersion)
	if err != nil {
		return "", err
	}

	if err = validateComponents(m.disableKubernetes, m.disableEtcd, versionContract, m.talosVersion); err != nil {
		return "", err
	}

	if m.disableKubernetes {
		versionContract = versionContract.DisableKubernetes()
	}

	if m.disableEtcd {
		versionContract = versionContract.DisableEtcd()
	}

	genOptions = append(genOptions, generate.WithVersionContract(versionContract))

	commentsFlags := encoder.CommentsDisabled

	if m.docsEnabled {
		commentsFlags |= encoder.CommentsDocs
	}

	if m.examplesEnabled {
		commentsFlags |= encoder.CommentsExamples
	}

	configBundleOpts := []bundle.Option{
		bundle.WithInputOptions(
			&bundle.InputOptions{
				ClusterName: m.clusterName,
				Endpoint:    m.clusterEndpoint,
				KubeVersion: strings.TrimPrefix(m.kubernetesVersion, "v"),
				GenOptions:  genOptions,
			},
		),
		bundle.WithVerbose(false),
	}

	addConfigPatch := func(configPatches []string, configOpt func([]configpatcher.Patch) bundle.Option) error {
		var patches []configpatcher.Patch

		patches, err = configpatcher.LoadPatches(configPatches)
		if err != nil {
			return fmt.Errorf("error parsing config patch: %w", err)
		}

		configBundleOpts = append(configBundleOpts, configOpt(patches))

		return nil
	}

	switch m.machineType { //nolint:exhaustive
	case machine.TypeControlPlane:
		if err = addConfigPatch(m.configPatches, bundle.WithPatchControlPlane); err != nil {
			return "", err
		}
	case machine.TypeWorker:
		if err = addConfigPatch(m.configPatches, bundle.WithPatchWorker); err != nil {
			return "", err
		}
	}

	configBundle, err := bundle.NewBundle(configBundleOpts...)
	if err != nil {
		return "", err
	}

	machineConfigBytes, err := configBundle.Serialize(commentsFlags, m.machineType)
	if err != nil {
		return "", err
	}

	return string(machineConfigBytes), nil
}

// GenerateInstallerImage generates the installer image name.
//
// Since Talos v1.14 the monolithic ghcr.io/siderolabs/installer image is no
// longer published with releases; the default installer is served by the Image
// Factory as <factory>/<platform>-installer/<schematic>:<version>. Mirror the
// upstream `talosctl gen config` default (metal platform, empty schematic).
func GenerateInstallerImage() string {
	return images.InstallerImage("metal")
}

func secretsBundleTomachineSecrets(secretsBundle *secrets.Bundle) (talosMachineSecretsResourceModelV1, error) {
	model := talosMachineSecretsResourceModelV1{
		ID: types.StringValue("machine_secrets"),
		MachineSecrets: machineSecrets{
			Cluster: machineSecretsCluster{
				ID:     types.StringValue(secretsBundle.Cluster.ID),
				Secret: types.StringValue(secretsBundle.Cluster.Secret),
			},
			Secrets: machineSecretsSecrets{
				BootstrapToken:            types.StringValue(secretsBundle.Secrets.BootstrapToken),
				SecretboxEncryptionSecret: types.StringValue(secretsBundle.Secrets.SecretboxEncryptionSecret),
			},
			TrustdInfo: machineSecretsTrustdInfo{
				Token: types.StringValue(secretsBundle.TrustdInfo.Token),
			},
			Certs: machineSecretsCerts{
				Etcd: machineSecretsCertKeyPair{
					Cert: types.StringValue(bytesToBase64(secretsBundle.Certs.Etcd.Crt)),
					Key:  types.StringValue(bytesToBase64(secretsBundle.Certs.Etcd.Key)),
				},
				K8s: machineSecretsCertKeyPair{
					Cert: types.StringValue(bytesToBase64(secretsBundle.Certs.K8s.Crt)),
					Key:  types.StringValue(bytesToBase64(secretsBundle.Certs.K8s.Key)),
				},
				K8sServiceAccount: machineSecretsCertsK8sServiceAccount{
					Key: types.StringValue(bytesToBase64(secretsBundle.Certs.K8sServiceAccount.Key)),
				},
				OS: machineSecretsCertKeyPair{
					Cert: types.StringValue(bytesToBase64(secretsBundle.Certs.OS.Crt)),
					Key:  types.StringValue(bytesToBase64(secretsBundle.Certs.OS.Key)),
				},
			},
		},
	}

	if secretsBundle.Certs.K8sAggregator.Crt != nil {
		model.MachineSecrets.Certs.K8sAggregator.Cert = types.StringValue(bytesToBase64(secretsBundle.Certs.K8sAggregator.Crt))
		model.MachineSecrets.Certs.K8sAggregator.Key = types.StringValue(bytesToBase64(secretsBundle.Certs.K8sAggregator.Key))
	}

	// support for talos < 1.3
	if secretsBundle.Secrets.AESCBCEncryptionSecret != "" {
		model.MachineSecrets.Secrets.AESCBCEncryptionSecret = types.StringValue(secretsBundle.Secrets.AESCBCEncryptionSecret)
	}

	cc, err := generateClientConfigurationWithTTL(secretsBundle, constants.TalosAPIDefaultCertificateValidityDuration)
	if err != nil {
		return model, err
	}

	model.ClientConfiguration = cc

	if osCert, certErr := secretsBundle.Certs.OS.GetCert(); certErr == nil {
		model.PostQuantum = types.BoolValue(secrets.IsPQC(osCert))
	} else {
		model.PostQuantum = types.BoolValue(false)
	}

	return model, nil
}

// generateClientConfigurationWithTTL generates a clientConfiguration with a TTL-based cert.
// Used by the managed talos_machine_secrets resource which stores and renews certs in state.
func generateClientConfigurationWithTTL(secretsBundle *secrets.Bundle, ttl time.Duration) (clientConfiguration, error) {
	if secretsBundle.Clock == nil {
		secretsBundle.Clock = secrets.NewFixedClock(time.Now())
	}

	clientcert, err := secretsBundle.GenerateTalosAPIClientCertificateWithTTL(role.MakeSet(role.Admin), ttl)
	if err != nil {
		return clientConfiguration{}, err
	}

	return clientConfiguration{
		CA:   types.StringValue(bytesToBase64(secretsBundle.Certs.OS.Crt)),
		Cert: types.StringValue(bytesToBase64(clientcert.Crt)),
		Key:  types.StringValue(bytesToBase64(clientcert.Key)),
	}, nil
}

// generateClientConfiguration generates a clientConfiguration from a secrets bundle.
//
// The admin client certificate and key are derived deterministically using HKDF
// (RFC 5869) seeded from the OS CA private key and all cert-relevant inputs.
// Same inputs always produce byte-identical output — no crypto/rand is used.
//
// Supports Ed25519, ECDSA P-256 and post-quantum ML-DSA OS CA keys (Talos uses Ed25519 before
// 1.15, and ECDSA P-384 or ML-DSA since). Ed25519 signing is deterministic by design (RFC 8032),
// ECDSA uses RFC 6979, and ML-DSA uses its deterministic signing variant (FIPS 204).
//
//nolint:cyclop
func generateClientConfiguration(secretsBundle *secrets.Bundle, clusterName string, notBefore, notAfter time.Time) (clientConfiguration, error) {
	caCertBlock, _ := pem.Decode(secretsBundle.Certs.OS.Crt)
	if caCertBlock == nil {
		return clientConfiguration{}, fmt.Errorf("error decoding OS CA certificate PEM")
	}

	caCert, err := stdlibx509.ParseCertificate(caCertBlock.Bytes)
	if err != nil {
		return clientConfiguration{}, fmt.Errorf("error parsing OS CA certificate: %w", err)
	}

	caKeyBlock, _ := pem.Decode(secretsBundle.Certs.OS.Key)
	if caKeyBlock == nil {
		return clientConfiguration{}, fmt.Errorf("error decoding OS CA private key PEM")
	}

	info := fmt.Sprintf("talos-clientconfig:v1:%s:%d:%d", clusterName, notBefore.Unix(), notAfter.Unix())
	deterministicReader := hkdf.New(sha256.New, secretsBundle.Certs.OS.Key, []byte("talos-clientconfig-v1"), []byte(info))

	serialBytes := make([]byte, 16)
	if _, err = deterministicReader.Read(serialBytes); err != nil {
		return clientConfiguration{}, fmt.Errorf("error deriving serial number: %w", err)
	}

	template := &stdlibx509.Certificate{
		SerialNumber: new(big.Int).SetBytes(serialBytes),
		Subject: pkix.Name{
			Organization: []string{"os:admin"},
		},
		NotBefore:   notBefore,
		NotAfter:    notAfter,
		KeyUsage:    stdlibx509.KeyUsageDigitalSignature,
		ExtKeyUsage: []stdlibx509.ExtKeyUsage{stdlibx509.ExtKeyUsageClientAuth},
	}

	var (
		certDER      []byte
		clientKeyPEM []byte
	)

	caKeyParsed, parseErr := parseCAPrivateKey(caKeyBlock)
	if parseErr != nil {
		return clientConfiguration{}, parseErr
	}

	switch caKey := caKeyParsed.(type) {
	case ed25519.PrivateKey:
		adminKeyBytes := make([]byte, ed25519.SeedSize)
		if _, err = deterministicReader.Read(adminKeyBytes); err != nil {
			return clientConfiguration{}, fmt.Errorf("error deriving admin key bytes: %w", err)
		}

		adminKey := ed25519.NewKeyFromSeed(adminKeyBytes)

		// Ed25519 signing is deterministic per RFC 8032 — rand reader is unused.
		certDER, err = stdlibx509.CreateCertificate(nil, template, caCert, adminKey.Public(), caKey)
		if err != nil {
			return clientConfiguration{}, fmt.Errorf("error signing admin certificate: %w", err)
		}

		adminKeyDER, marshalErr := stdlibx509.MarshalPKCS8PrivateKey(adminKey)
		if marshalErr != nil {
			return clientConfiguration{}, fmt.Errorf("error marshaling admin private key: %w", marshalErr)
		}

		clientKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: adminKeyDER})

	case *ecdsa.PrivateKey:
		adminKeyBytes := make([]byte, 32)
		if _, err = deterministicReader.Read(adminKeyBytes); err != nil {
			return clientConfiguration{}, fmt.Errorf("error deriving admin key bytes: %w", err)
		}

		adminKey, ecParseErr := ecdsa.ParseRawPrivateKey(elliptic.P256(), adminKeyBytes)
		if ecParseErr != nil {
			return clientConfiguration{}, fmt.Errorf("error parsing derived admin key: %w", ecParseErr)
		}

		caSigner := &deterministicECDSASigner{key: caKey}

		certDER, err = stdlibx509.CreateCertificate(nil, template, caCert, &adminKey.PublicKey, caSigner)
		if err != nil {
			return clientConfiguration{}, fmt.Errorf("error signing admin certificate: %w", err)
		}

		adminKeyDER, marshalErr := stdlibx509.MarshalECPrivateKey(adminKey)
		if marshalErr != nil {
			return clientConfiguration{}, fmt.Errorf("error marshaling admin private key: %w", marshalErr)
		}

		clientKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: adminKeyDER})

	case *mldsa.PrivateKey:
		adminSeed := make([]byte, mldsaSeedSize)
		if _, err = deterministicReader.Read(adminSeed); err != nil {
			return clientConfiguration{}, fmt.Errorf("error deriving admin key seed: %w", err)
		}

		adminKey, mldsaErr := mldsa.NewPrivateKey(caKey.PublicKey().Parameters(), adminSeed)
		if mldsaErr != nil {
			return clientConfiguration{}, fmt.Errorf("error deriving admin key: %w", mldsaErr)
		}

		certDER, err = stdlibx509.CreateCertificate(nil, template, caCert, adminKey.PublicKey(), &deterministicMLDSASigner{key: caKey})
		if err != nil {
			return clientConfiguration{}, fmt.Errorf("error signing admin certificate: %w", err)
		}

		adminKeyDER, marshalErr := stdlibx509.MarshalPKCS8PrivateKey(adminKey)
		if marshalErr != nil {
			return clientConfiguration{}, fmt.Errorf("error marshaling admin private key: %w", marshalErr)
		}

		clientKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: adminKeyDER})

	default:
		return clientConfiguration{}, fmt.Errorf("unsupported OS CA private key type: %T", caKeyParsed)
	}

	clientCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	return clientConfiguration{
		CA:   types.StringValue(bytesToBase64(secretsBundle.Certs.OS.Crt)),
		Cert: types.StringValue(bytesToBase64(clientCertPEM)),
		Key:  types.StringValue(bytesToBase64(clientKeyPEM)),
	}, nil
}

// parseCAPrivateKey parses a PEM block into an ed25519.PrivateKey, *ecdsa.PrivateKey or *mldsa.PrivateKey.
func parseCAPrivateKey(block *pem.Block) (any, error) {
	switch block.Type {
	case "EC PRIVATE KEY":
		key, err := stdlibx509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("error parsing OS CA private key: %w", err)
		}

		return key, nil

	case "ED25519 PRIVATE KEY", "PRIVATE KEY":
		parsed, err := stdlibx509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("error parsing OS CA private key: %w", err)
		}

		switch k := parsed.(type) {
		case ed25519.PrivateKey:
			return k, nil
		case *ecdsa.PrivateKey:
			return k, nil
		case *mldsa.PrivateKey:
			return k, nil
		default:
			return nil, fmt.Errorf("unsupported OS CA private key type in PKCS#8: %T", parsed)
		}

	default:
		return nil, fmt.Errorf("unsupported OS CA private key PEM type: %s", block.Type)
	}
}

type clientConfigTimestampError struct {
	summary string
	detail  string
}

func (e *clientConfigTimestampError) Error() string { return e.detail }

// resolveClientConfigTimestamps resolves notBefore/notAfter for the admin client certificate.
// When notBeforeStr is non-empty it parses the RFC3339 timestamp and adds crtTTLStr (default 87600h).
// When notBeforeStr is empty it reads the timestamps from the OS CA PEM.
func resolveClientConfigTimestamps(notBeforeStr, crtTTLStr string, osCACert []byte) (notBefore, notAfter time.Time, tsErr *clientConfigTimestampError) {
	if notBeforeStr != "" {
		var err error

		notBefore, err = time.Parse(time.RFC3339, notBeforeStr)
		if err != nil {
			return time.Time{}, time.Time{}, &clientConfigTimestampError{
				summary: "invalid not_before",
				detail:  fmt.Sprintf("unable to parse not_before %q as RFC3339: %s", notBeforeStr, err.Error()),
			}
		}

		crtTTL := 87600 * time.Hour

		if crtTTLStr != "" {
			crtTTL, err = time.ParseDuration(crtTTLStr)
			if err != nil {
				return time.Time{}, time.Time{}, &clientConfigTimestampError{
					summary: "invalid crt_ttl",
					detail:  fmt.Sprintf("unable to parse crt_ttl %q: %s", crtTTLStr, err.Error()),
				}
			}
		}

		return notBefore, notBefore.Add(crtTTL), nil
	}

	block, _ := pem.Decode(osCACert)
	if block == nil {
		return time.Time{}, time.Time{}, &clientConfigTimestampError{
			summary: "failed to parse Talos OS CA certificate",
			detail:  "PEM block is nil",
		}
	}

	caCert, err := stdlibx509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, time.Time{}, &clientConfigTimestampError{
			summary: "failed to parse Talos OS CA certificate",
			detail:  err.Error(),
		}
	}

	return caCert.NotBefore, caCert.NotAfter, nil
}

func machineSecretsToSecretsBundle(model talosMachineSecretsResourceModelV1) (*secrets.Bundle, error) {
	secretsBundle := &secrets.Bundle{
		Cluster: &secrets.Cluster{
			ID:     model.MachineSecrets.Cluster.ID.ValueString(),
			Secret: model.MachineSecrets.Cluster.Secret.ValueString(),
		},
		Secrets: &secrets.Secrets{
			BootstrapToken:            model.MachineSecrets.Secrets.BootstrapToken.ValueString(),
			SecretboxEncryptionSecret: model.MachineSecrets.Secrets.SecretboxEncryptionSecret.ValueString(),
		},
		TrustdInfo: &secrets.TrustdInfo{
			Token: model.MachineSecrets.TrustdInfo.Token.ValueString(),
		},
	}

	if model.MachineSecrets.Secrets.AESCBCEncryptionSecret.ValueString() != "" {
		secretsBundle.Secrets.AESCBCEncryptionSecret = model.MachineSecrets.Secrets.AESCBCEncryptionSecret.ValueString()
	}

	etcdCert, err := base64ToBytes(model.MachineSecrets.Certs.Etcd.Cert.ValueString())
	if err != nil {
		return nil, err
	}

	etcdKey, err := base64ToBytes(model.MachineSecrets.Certs.Etcd.Key.ValueString())
	if err != nil {
		return nil, err
	}

	k8sCert, err := base64ToBytes(model.MachineSecrets.Certs.K8s.Cert.ValueString())
	if err != nil {
		return nil, err
	}

	k8sKey, err := base64ToBytes(model.MachineSecrets.Certs.K8s.Key.ValueString())
	if err != nil {
		return nil, err
	}

	k8sAggregatorCert, err := base64ToBytes(model.MachineSecrets.Certs.K8sAggregator.Cert.ValueString())
	if err != nil {
		return nil, err
	}

	k8sAggregatorKey, err := base64ToBytes(model.MachineSecrets.Certs.K8sAggregator.Key.ValueString())
	if err != nil {
		return nil, err
	}

	k8sServiceAccountKey, err := base64ToBytes(model.MachineSecrets.Certs.K8sServiceAccount.Key.ValueString())
	if err != nil {
		return nil, err
	}

	osCert, err := base64ToBytes(model.MachineSecrets.Certs.OS.Cert.ValueString())
	if err != nil {
		return nil, err
	}

	osKey, err := base64ToBytes(model.MachineSecrets.Certs.OS.Key.ValueString())
	if err != nil {
		return nil, err
	}

	secretsBundle.Certs = &secrets.Certs{
		Etcd: &x509.PEMEncodedCertificateAndKey{
			Crt: etcdCert,
			Key: etcdKey,
		},
		K8s: &x509.PEMEncodedCertificateAndKey{
			Crt: k8sCert,
			Key: k8sKey,
		},
		K8sAggregator: &x509.PEMEncodedCertificateAndKey{
			Crt: k8sAggregatorCert,
			Key: k8sAggregatorKey,
		},
		K8sServiceAccount: &x509.PEMEncodedKey{
			Key: k8sServiceAccountKey,
		},
		OS: &x509.PEMEncodedCertificateAndKey{
			Crt: osCert,
			Key: osKey,
		},
	}

	return secretsBundle, nil
}

func validateVersionContract(version string) (*config.VersionContract, error) {
	versionContract, err := config.ParseContractFromVersion(version)
	if err != nil {
		return nil, err
	}

	return versionContract, nil
}

func talosClientOp(ctx context.Context, endpoint, node string, tc *clientconfig.Config, opFunc func(ctx context.Context, c *client.Client) error) error {
	nodeCtx := client.WithNode(ctx, node)

	c, err := client.New(ctx, client.WithTLSConfig(&tls.Config{
		InsecureSkipVerify: true,
	}), client.WithEndpoints(endpoint))
	if err != nil {
		return err
	}

	_, err = c.Disks(nodeCtx)
	if err != nil {
		c.Close() //nolint:errcheck

		c, err = client.New(ctx, client.WithConfig(tc), client.WithEndpoints(endpoint))
		if err != nil {
			return err
		}
	}
	defer c.Close() //nolint:errcheck

	return opFunc(nodeCtx, c)
}

// talosClientFactory implements action.ClientFactory for all tracker-based operations.
// It builds a fresh client per call: insecure first (maintenance mode), falling back to
// cert-based when the node is already in normal operating mode. action.GRPCDialOptions()
// enables keepalive (10s/5s) and disabled backoff so gRPC reconnects quickly after reboot.
type talosClientFactory struct {
	talosConfig *clientconfig.Config
	endpoint    string
	nodes       []string
}

func newTalosClientFactory(talosConfig *clientconfig.Config, endpoint string, nodes []string) *talosClientFactory {
	return &talosClientFactory{
		talosConfig: talosConfig,
		endpoint:    endpoint,
		nodes:       nodes,
	}
}

func (f *talosClientFactory) BuildClient(ctx context.Context, node string) (context.Context, *client.Client, error) {
	dialOpts := action.GRPCDialOptions()

	c, err := client.New(ctx,
		client.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec
		client.WithEndpoints(f.endpoint),
		client.WithGRPCDialOptions(dialOpts...),
	)
	if err != nil {
		return nil, nil, err
	}

	nodeCtx := client.WithNode(ctx, node)

	if _, testErr := c.Disks(nodeCtx); testErr != nil {
		c.Close() //nolint:errcheck

		c, err = client.New(ctx,
			client.WithConfig(f.talosConfig),
			client.WithEndpoints(f.endpoint),
			client.WithGRPCDialOptions(dialOpts...),
		)
		if err != nil {
			return nil, nil, err
		}
	}

	return client.WithNode(ctx, node), c, nil
}

func (f *talosClientFactory) Nodes() []string {
	return f.nodes
}

type talosVersionValidator struct{}

func talosVersionValid() talosVersionValidator {
	return talosVersionValidator{}
}

func (v talosVersionValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	version := req.ConfigValue.ValueString()

	_, err := validateVersionContract(version)
	if err != nil {
		resp.Diagnostics.AddError("Invalid version", err.Error())
	}
}

func (v talosVersionValidator) Description(_ context.Context) string {
	return "Validates that the talos version is valid"
}

func (v talosVersionValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

type goDurationValidator struct{}

func goDurationValid() goDurationValidator {
	return goDurationValidator{}
}

func (v goDurationValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	if _, err := time.ParseDuration(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid duration",
			fmt.Sprintf("unable to parse duration %q: %s", req.ConfigValue.ValueString(), err.Error()),
		)
	}
}

func (v goDurationValidator) Description(_ context.Context) string {
	return "Validates that the value is a valid Go duration string (e.g. \"8760h\", \"87600h\")"
}

func (v goDurationValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

type positiveDurationValidator struct{}

func positiveDurationValid() positiveDurationValidator {
	return positiveDurationValidator{}
}

// ValidateString rejects zero and negative durations. Parse failures are goDurationValid's
// job — silently return here rather than pile a second, misleading diagnostic onto an
// already-invalid value.
func (v positiveDurationValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	d, err := time.ParseDuration(req.ConfigValue.ValueString())
	if err != nil {
		return
	}

	if d <= 0 {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid duration",
			fmt.Sprintf("duration %q must be greater than zero", req.ConfigValue.ValueString()),
		)
	}
}

func (v positiveDurationValidator) Description(_ context.Context) string {
	return "Validates that the value is a positive Go duration"
}

func (v positiveDurationValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

type rfc3339Validator struct{}

func rfc3339Valid() rfc3339Validator {
	return rfc3339Validator{}
}

func (v rfc3339Validator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	if _, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"invalid not_before",
			fmt.Sprintf("unable to parse not_before %q as RFC3339: %s", req.ConfigValue.ValueString(), err.Error()),
		)
	}
}

func (v rfc3339Validator) Description(_ context.Context) string {
	return "must be a valid RFC3339 timestamp (e.g. \"2024-01-01T00:00:00Z\")"
}

func (v rfc3339Validator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func validateClusterEndpoint(endpoint string) error {
	// Validate url input to ensure it has https:// scheme before we attempt to gen
	u, err := url.Parse(endpoint)
	if err != nil {
		if !strings.Contains(endpoint, "/") {
			// not a URL, could be just host:port
			u = &url.URL{
				Host: endpoint,
			}
		} else {
			return fmt.Errorf("failed to parse the cluster endpoint URL: %w", err)
		}
	}

	if u.Scheme == "" {
		if u.Port() == "" {
			return fmt.Errorf("no scheme and port specified for the cluster endpoint URL\ntry: %q", fixControlPlaneEndpoint(u))
		}

		return fmt.Errorf("no scheme specified for the cluster endpoint URL\ntry: %q", fixControlPlaneEndpoint(u))
	}

	if u.Scheme != "https" {
		return fmt.Errorf("the control plane endpoint URL should have scheme https://\ntry: %q", fixControlPlaneEndpoint(u))
	}

	if err = sideronet.ValidateEndpointURI(endpoint); err != nil {
		return fmt.Errorf("error validating the cluster endpoint URL: %w", err)
	}

	return nil
}

func fixControlPlaneEndpoint(u *url.URL) *url.URL {
	// handle the case when the hostname/IP is given without the port, it parses as URL Path
	if u.Scheme == "" && u.Host == "" && u.Path != "" {
		u.Host = u.Path
		u.Path = ""
	}

	u.Scheme = "https"

	if u.Port() == "" {
		u.Host = fmt.Sprintf("%s:%d", u.Host, constants.DefaultControlPlanePort)
	}

	return u
}

func bytesToBase64(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}

func base64ToBytes(in string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(in)
}

func talosClientTFConfigToTalosClientConfig(clusterName, ca, cert, key string) (*clientconfig.Config, error) {
	caCert, err := base64ToBytes(ca)
	if err != nil {
		return nil, err
	}

	clientCert, err := base64ToBytes(cert)
	if err != nil {
		return nil, err
	}

	clientKey, err := base64ToBytes(key)
	if err != nil {
		return nil, err
	}

	talosConfig := clientconfig.NewConfig(
		clusterName,
		nil,
		caCert,
		&x509.PEMEncodedCertificateAndKey{
			Crt: clientCert,
			Key: clientKey,
		},
	)

	return talosConfig, nil
}

// ipAddressValidator rejects anything that is not an IP address.
//
// The cluster health checks match nodes against the addresses Kubernetes reports for them
// (cluster.NodesMatch over Node.Status.Addresses), so node lists have to be IPs — a
// hostname cannot be compared, and resolving one could yield a VIP or load balancer
// address that parses but never matches. talosctl has the same restriction on its
// equivalent flags. See issue #382.
type ipAddressValidator struct{}

func ipAddressValid() ipAddressValidator {
	return ipAddressValidator{}
}

func (v ipAddressValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	value := req.ConfigValue.ValueString()

	if _, err := netip.ParseAddr(value); err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid IP address",
			fmt.Sprintf(
				"%q is not an IP address. Cluster health checks compare nodes against the addresses "+
					"Kubernetes reports for them, so this has to be the node's IP rather than a hostname. "+
					"Use `endpoint`/`endpoints` if you need to reach the cluster through a hostname.",
				value,
			),
		)
	}
}

func (v ipAddressValidator) Description(_ context.Context) string {
	return "Validates that the value is an IP address"
}

func (v ipAddressValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

// isDigestPinnedImage reports whether an OCI image reference is pinned by digest
// (e.g. "repo@sha256:<hex>") rather than by tag. Digest references fully identify
// the image on their own, so callers should not try to extract or replace a tag
// component from one.
func isDigestPinnedImage(imageRef string) bool {
	return strings.Contains(imageRef, "@")
}

// parseK8sEndpoint parses a Kubernetes API endpoint of the form
// [https://]host[:port][/] and returns it as "host:port", the form expected by
// cluster.KubernetesClient.ForceEndpoint. ForceEndpoint only strips the scheme,
// so a trailing slash or path would otherwise end up in the port. The port
// defaults to the Kubernetes API port when omitted, matching talosctl.
//
//nolint:gocyclo,cyclop
func parseK8sEndpoint(endpoint string) (string, error) {
	const defaultPort = constants.DefaultControlPlanePort

	invalid := func(reason string) (string, error) {
		return "", fmt.Errorf("invalid Kubernetes endpoint %q: %s", endpoint, reason)
	}

	// Bare IPv4 or IPv6, including IPv6 zones.
	if addr, err := netip.ParseAddr(endpoint); err == nil {
		return hostPortWithoutScheme(addr.String(), defaultPort), nil
	}

	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return invalid(err.Error())
	}

	if u.Scheme != "https" {
		return invalid("only https is supported")
	}

	if u.Host == "" || u.Hostname() == "" {
		return invalid("host is empty")
	}

	if u.User != nil {
		return invalid("credentials are not allowed")
	}

	if (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" {
		return invalid("paths, queries and fragments are not allowed")
	}

	host := u.Hostname()

	// IPv6 must be valid and bracketed in URLs.
	if strings.Contains(host, ":") {
		if _, err := netip.ParseAddr(host); err != nil {
			return invalid("invalid IPv6 address")
		}

		if !strings.HasPrefix(u.Host, "[") {
			return invalid("IPv6 address must be bracketed")
		}
	}

	if strings.HasSuffix(u.Host, ":") {
		return invalid("port is empty")
	}

	port := defaultPort

	if rawPort := u.Port(); rawPort != "" {
		n, err := strconv.ParseUint(rawPort, 10, 16)
		if err != nil || n == 0 {
			return invalid("invalid port")
		}

		port = int(n)
	}

	return hostPortWithoutScheme(host, port), nil
}

// hostPortWithoutScheme joins host and port the way a URL authority is
// written, so IPv6 zones keep their %25 escaping, without the leading "//".
func hostPortWithoutScheme(host string, port int) string {
	return strings.TrimPrefix((&url.URL{Host: net.JoinHostPort(host, strconv.Itoa(port))}).String(), "//")
}

type k8sEndpointValidator struct{}

func k8sEndpointValid() k8sEndpointValidator {
	return k8sEndpointValidator{}
}

func (v k8sEndpointValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	if _, err := parseK8sEndpoint(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid Kubernetes endpoint", err.Error())
	}
}

func (v k8sEndpointValidator) Description(_ context.Context) string {
	return "Validates that the value is a Kubernetes API endpoint of the form https://<ip or host>:<port>/"
}

func (v k8sEndpointValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
