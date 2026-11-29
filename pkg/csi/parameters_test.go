/*
Copyright 2023 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csi_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/csi"
)

func Test_ExtractAndDefaultParameters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		msg     string
		params  map[string]string
		storage csi.StorageParameters
	}{
		{
			msg: "Empty params",
			params: map[string]string{
				csi.StorageIDKey: "local-lvm",
			},
			storage: csi.StorageParameters{
				StorageID: "local-lvm",
				Backup:    new(false),
				IOThread:  true,
			},
		},
		{
			msg: "SSD disk",
			params: map[string]string{
				csi.StorageIDKey:    "local-lvm",
				csi.StorageSSDKey:   "true",
				csi.StorageCacheKey: "directsync",
			},
			storage: csi.StorageParameters{
				StorageID: "local-lvm",
				Cache:     "directsync",
				Backup:    new(false),
				IOThread:  true,
				SSD:       new(true),
				Discard:   "on",
			},
		},
		{
			msg: "discard without ssd emulation",
			params: map[string]string{
				csi.StorageIDKey:      "local-lvm",
				csi.StorageDiscardKey: "on",
			},
			storage: csi.StorageParameters{
				StorageID: "local-lvm",
				Backup:    new(false),
				IOThread:  true,
				Discard:   "on",
			},
		},
		{
			msg: "explicit discard is not overridden by ssd",
			params: map[string]string{
				csi.StorageIDKey:      "local-lvm",
				csi.StorageSSDKey:     "true",
				csi.StorageDiscardKey: "ignore",
			},
			storage: csi.StorageParameters{
				StorageID: "local-lvm",
				Backup:    new(false),
				IOThread:  true,
				SSD:       new(true),
				Discard:   "ignore",
			},
		},
		{
			msg: "disk limits",
			params: map[string]string{
				csi.StorageIDKey:       "local-lvm",
				csi.StorageSSDKey:      "true",
				csi.StorageDiskIOPSKey: "100",
			},
			storage: csi.StorageParameters{
				StorageID: "local-lvm",
				Backup:    new(false),
				IOThread:  true,
				SSD:       new(true),
				Discard:   "on",
				Iops:      new(100),
				IopsRead:  new(100),
				IopsWrite: new(100),
			},
		},
		{
			msg: "ovverid disk backup",
			params: map[string]string{
				csi.StorageIDKey:       "local-lvm",
				csi.StorageSSDKey:      "true",
				csi.StorageDiskIOPSKey: "100",
				"backup":               "1",
			},
			storage: csi.StorageParameters{
				StorageID: "local-lvm",
				Backup:    new(true),
				IOThread:  true,
				SSD:       new(true),
				Discard:   "on",
				Iops:      new(100),
				IopsRead:  new(100),
				IopsWrite: new(100),
			},
		},
		{
			msg: "replication disk",
			params: map[string]string{
				csi.StorageIDKey: "local-lvm",
				"backup":         "true",
				"replicate":      "true",
				"replicateZones": "zone1,zone2",
			},
			storage: csi.StorageParameters{
				StorageID:      "local-lvm",
				Backup:         new(true),
				IOThread:       true,
				Replicate:      true,
				ReplicateZones: "zone1,zone2",
			},
		},
	}

	for _, testCase := range tests {
		t.Run(fmt.Sprint(testCase.msg), func(t *testing.T) {
			t.Parallel()

			storage, err := csi.ExtractParameters(testCase.params)

			assert.Nil(t, err)
			assert.Equal(t, testCase.storage, storage)
		})
	}
}

func Test_ToMap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		msg     string
		storage csi.StorageParameters
		params  map[string]string
	}{
		{
			msg: "Empty params",
			storage: csi.StorageParameters{
				StorageID:     "local-lvm",
				StorageFormat: "raw",
			},
			params: map[string]string{
				"iothread":      "0",
				"replicate":     "0",
				"storage":       "local-lvm",
				"storageFormat": "raw",
			},
		},
		{
			msg: "Params with IOThread and limits",
			storage: csi.StorageParameters{
				Cache:     "directsync",
				IOThread:  true,
				SpeedMbps: new(100),
			},
			params: map[string]string{
				"cache":     "directsync",
				"iothread":  "1",
				"diskMBps":  "100",
				"replicate": "0",
			},
		},
		{
			msg: "Params with replication",
			storage: csi.StorageParameters{
				Cache:             "directsync",
				IOThread:          true,
				Replicate:         true,
				ReplicateZones:    "zone1,zone2",
				ReplicateSchedule: "*/30",
			},
			params: map[string]string{
				"cache":             "directsync",
				"iothread":          "1",
				"replicate":         "1",
				"replicateSchedule": "*/30",
				"replicateZones":    "zone1,zone2",
			},
		},
		{
			msg: "resize parameters",
			storage: csi.StorageParameters{
				ResizeRequired:  new(true),
				ResizeSizeBytes: 1024 * 1024 * 1024,
			},
			params: map[string]string{
				"iothread":        "0",
				"replicate":       "0",
				"resizeRequired":  "1",
				"resizeSizeBytes": "1073741824",
			},
		},
	}

	for _, testCase := range tests {
		t.Run(fmt.Sprint(testCase.msg), func(t *testing.T) {
			t.Parallel()

			storage := testCase.storage.ToMap()
			assert.Equal(t, testCase.params, storage)
		})
	}
}

func Test_ExtractModifyVolumeParameters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		msg     string
		params  map[string]string
		storage csi.ModifyVolumeParameters
	}{
		{
			msg:     "Empty params",
			params:  map[string]string{},
			storage: csi.ModifyVolumeParameters{},
		},
		{
			msg: "Backup volume",
			params: map[string]string{
				"backup": "true",
			},
			storage: csi.ModifyVolumeParameters{
				Backup: new(true),
			},
		},
		{
			msg: "BW limits",
			params: map[string]string{
				"diskIOPS": "100",
				"diskMBps": "100",
			},
			storage: csi.ModifyVolumeParameters{
				Iops:           new(100),
				IopsRead:       new(100),
				IopsWrite:      new(100),
				SpeedMbps:      new(100),
				ReadSpeedMbps:  new(100),
				WriteSpeedMbps: new(100),
			},
		},
	}

	for _, testCase := range tests {
		t.Run(fmt.Sprint(testCase.msg), func(t *testing.T) {
			t.Parallel()

			storage, err := csi.ExtractModifyVolumeParameters(testCase.params)

			assert.Nil(t, err)
			assert.Equal(t, testCase.storage, storage)
		})
	}
}

func Test_MergeMap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		msg      string
		storage  csi.ModifyVolumeParameters
		params   map[string]string
		expected map[string]string
	}{
		{
			msg:     "Empty modify params",
			storage: csi.ModifyVolumeParameters{},
			params: map[string]string{
				"storage": "lvm",
				"ssd":     "true",
			},
			expected: map[string]string{
				"storage": "lvm",
				"ssd":     "true",
			},
		},
		{
			msg: "Backup param",
			storage: csi.ModifyVolumeParameters{
				Backup: new(true),
			},
			params: map[string]string{
				"storage":   "lvm",
				"ssd":       "true",
				"blockSize": "1024",
			},
			expected: map[string]string{
				"backup":    "1",
				"storage":   "lvm",
				"ssd":       "true",
				"blockSize": "1024",
			},
		},
		{
			msg: "Discard param",
			storage: csi.ModifyVolumeParameters{
				Discard: new("on"),
			},
			params: map[string]string{
				"storage": "lvm",
			},
			expected: map[string]string{
				"discard": "on",
				"storage": "lvm",
			},
		},
		{
			msg: "IOPS and MBps params",
			storage: csi.ModifyVolumeParameters{
				Iops:      new(100),
				SpeedMbps: new(50),
			},
			params: map[string]string{
				"storage":  "lvm",
				"diskIOPS": "10",
			},
			expected: map[string]string{
				"diskIOPS": "100",
				"diskMBps": "50",
				"storage":  "lvm",
			},
		},
		{
			msg:     "Resize param",
			storage: csi.ModifyVolumeParameters{},
			params: map[string]string{
				"storage":         "lvm",
				"resizeRequired":  "true",
				"resizeSizeBytes": "1024",
			},
			expected: map[string]string{
				"storage":         "lvm",
				"resizeRequired":  "true",
				"resizeSizeBytes": "1024",
			},
		},
	}

	for _, testCase := range tests {
		t.Run(fmt.Sprint(testCase.msg), func(t *testing.T) {
			t.Parallel()

			storage := testCase.storage.MergeMap(testCase.params)
			assert.Equal(t, testCase.expected, storage)
		})
	}
}
