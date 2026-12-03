// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package talos

import (
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

// TestDiskspecToTFTypesDeviceMapper checks that the device-mapper fields of a disk,
// reported since Talos 1.15, end up in their own attributes and not in each other's.
func TestDiskspecToTFTypesDeviceMapper(t *testing.T) {
	t.Parallel()

	got := diskspecToTFTypes(block.DiskSpec{
		DevPath:          "/dev/dm-0",
		DeviceMapperName: "mpatha",
		DeviceMapperUUID: "mpath-3600a0980",
		DeviceMapperKind: "mpath",
	})

	for name, tc := range map[string]struct{ got, want string }{
		"device_mapper_name": {got.DeviceMapperName.ValueString(), "mpatha"},
		"device_mapper_uuid": {got.DeviceMapperUUID.ValueString(), "mpath-3600a0980"},
		"device_mapper_kind": {got.DeviceMapperKind.ValueString(), "mpath"},
		"dev_path":           {got.DevPath.ValueString(), "/dev/dm-0"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", name, tc.got, tc.want)
		}
	}

	// A disk that is not a device-mapper disk, or a node that does not report it,
	// gives empty strings, like every other optional field of the disk.
	plain := diskspecToTFTypes(block.DiskSpec{DevPath: "/dev/sda"})

	if plain.DeviceMapperName.ValueString() != "" || plain.DeviceMapperUUID.ValueString() != "" || plain.DeviceMapperKind.ValueString() != "" {
		t.Errorf("a plain disk has device-mapper values: %q, %q, %q", plain.DeviceMapperName, plain.DeviceMapperUUID, plain.DeviceMapperKind)
	}
}
