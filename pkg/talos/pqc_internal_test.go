// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos //nolint:testpackage

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/gendata"
)

// TestSecretsBundleToMachineSecretsPQC checks that a bundle with a post-quantum (ML-DSA)
// Talos API CA, as made by `talosctl rotate-ca --with-pqc`, converts to machine secrets.
func TestSecretsBundleToMachineSecretsPQC(t *testing.T) {
	t.Parallel()

	versionContract, err := validateVersionContract(gendata.VersionTag)
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), versionContract, secrets.WithPQC(secrets.PKITalos))
	if err != nil {
		t.Fatal(err)
	}

	state, err := secretsBundleTomachineSecrets(bundle)
	if err != nil {
		t.Fatalf("convert PQC secrets bundle: %s", err)
	}

	if state.ClientConfiguration.Cert.ValueString() == "" {
		t.Fatal("no client certificate")
	}

	notBefore := time.Now().Truncate(time.Second)
	notAfter := notBefore.Add(time.Hour)

	cc, err := generateClientConfiguration(bundle, "test", notBefore, notAfter)
	if err != nil {
		t.Fatalf("generate client configuration: %s", err)
	}

	again, err := generateClientConfiguration(bundle, "test", notBefore, notAfter)
	if err != nil {
		t.Fatal(err)
	}

	if cc != again {
		t.Fatal("client configuration is not deterministic")
	}

	caPEM, err := base64.StdEncoding.DecodeString(cc.CA.ValueString())
	if err != nil {
		t.Fatal(err)
	}

	certPEM, err := base64.StdEncoding.DecodeString(cc.Cert.ValueString())
	if err != nil {
		t.Fatal(err)
	}

	caBlock, _ := pem.Decode(caPEM)
	certBlock, _ := pem.Decode(certPEM)

	if caBlock == nil || certBlock == nil {
		t.Fatal("cannot decode PEM")
	}

	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	if cert.SignatureAlgorithm != x509.MLDSA65 {
		t.Fatalf("unexpected signature algorithm %s", cert.SignatureAlgorithm)
	}

	if err = cert.CheckSignatureFrom(caCert); err != nil {
		t.Fatalf("client certificate is not signed by the CA: %s", err)
	}
}
