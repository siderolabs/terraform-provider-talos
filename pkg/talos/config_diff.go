// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/textdiff"
)

const (
	// maxConfigDiffLines bounds the redacted config diff shown at plan time.
	maxConfigDiffLines = 200

	// configDiffFetchTimeout bounds reading the active machine configuration of the node at plan time.
	configDiffFetchTimeout = 15 * time.Second
)

// errConfigDiff is returned for every failure of the redacted diff. It never wraps the
// underlying error, as parser errors can quote the (secret) content being parsed.
var errConfigDiff = errors.New("failed to render the redacted machine configuration")

// redactedConfigDiff returns the unified diff between two machine configurations (the live one can be empty),
// after the secrets Talos knows of were redacted in both (RedactSecrets). Anything else is shown as is.
// It is empty when the redacted configurations are the same.
//
// Neither the returned diff nor the error ever contains a value of the configurations: parsing errors are not
// propagated, as they can quote the content.
func redactedConfigDiff(live, desired []byte) (diff string, err error) {
	defer func() {
		if recover() != nil { // never print the recovered value, it could hold content
			diff, err = "", errConfigDiff
		}
	}()

	liveRedacted, err := redactConfig(live)
	if err != nil {
		return "", err
	}

	desiredRedacted, err := redactConfig(desired)
	if err != nil {
		return "", err
	}

	diff, err = textdiff.Diff(liveRedacted, desiredRedacted)
	if err != nil {
		return "", errConfigDiff
	}

	return diff, nil
}

// redactConfig returns the YAML of the machine configuration with the secrets Talos knows of redacted.
func redactConfig(raw []byte) (string, error) {
	return encodeConfig(raw, true)
}

// encodeConfig parses the machine configuration and encodes it again, without comments, with the secrets Talos
// knows of redacted when redact is set. Parsing and encoding drop the differences which don't matter to Talos
// (e.g. empty fields), so encoded configurations can be compared.
func encodeConfig(raw []byte, redact bool) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}

	provider, err := configloader.NewFromBytes(raw)
	if err != nil {
		return "", errConfigDiff
	}

	if redact {
		provider = provider.RedactSecrets(constants.Redacted)
	}

	encoded, err := provider.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return "", errConfigDiff
	}

	return string(encoded), nil
}

// sameConfigs reports whether both machine configurations are the same once parsed and encoded by Talos,
// secrets included. It is false when either can't be parsed.
func sameConfigs(live, desired []byte) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()

	liveEncoded, err := encodeConfig(live, false)
	if err != nil {
		return false
	}

	desiredEncoded, err := encodeConfig(desired, false)
	if err != nil {
		return false
	}

	return liveEncoded == desiredEncoded
}

// truncateConfigDiff keeps the first maxLines lines of the diff.
func truncateConfigDiff(diff string, maxLines int) string {
	lines := strings.SplitAfter(diff, "\n")
	if len(lines) <= maxLines {
		return diff
	}

	return strings.Join(lines[:maxLines], "") + fmt.Sprintf("\n... (diff truncated, %d more lines)\n", len(lines)-maxLines)
}

// configDiffWarning returns the summary and detail of the plan warning showing the redacted diff between the
// active machine configuration of the node and the planned one. The detail only holds redacted content.
//
// The node is in the summary, as Terraform consolidates warnings which have the same summary, and only shows
// the detail of the first one.
//
// ignoreK8sTags is set when the next apply skips a difference of the Kubernetes image tags (see
// configDiffIgnoresK8sTags): configurations which only differ by those tags are then reported as such.
func configDiffWarning(node string, live, desired []byte, ignoreK8sTags bool) (summary, detail string) {
	summary = fmt.Sprintf("Machine configuration changes on %s (secrets redacted)", node)

	// the diff is shown when the hash in the state differs, which can also happen while the configurations
	// are the same (e.g. after an import, or when the way the hash is computed changed)
	// they are compared once parsed and encoded, as the diff is, so a difference which disappears in parsing
	// (e.g. an empty field) is not reported as a change of secrets
	if sameConfigs(live, desired) {
		return summary, "The active and planned machine configurations are identical."
	}

	if ignoreK8sTags {
		liveHash, liveOK := K8sManagedConfigHash(live)
		desiredHash, desiredOK := K8sManagedConfigHash(desired)

		if liveOK && desiredOK && liveHash == desiredHash {
			return summary, "The active and planned machine configurations are identical, apart from the tags of " +
				"the Kubernetes images, which apply does not change (ignore_kubernetes_upgrade_drift)."
		}
	}

	diff, err := redactedConfigDiff(live, desired)
	if err != nil {
		return summary, fmt.Sprintf("The diff of the machine configuration can't be shown: %v.", err)
	}

	if diff == "" {
		return summary, "The redacted active and planned machine configurations are the same: " +
			"only secrets which are redacted changed."
	}

	return summary, "Active (---) to planned (+++) machine configuration, with the secrets known to Talos redacted.\n\n" +
		truncateConfigDiff(diff, maxConfigDiffLines)
}
