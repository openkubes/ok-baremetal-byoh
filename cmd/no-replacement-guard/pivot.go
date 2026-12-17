// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"

	"github.com/openkubes/ok-baremetal-byoh/internal/safety/noreplacement"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func configurePivot(guards *noreplacement.InPlaceGuards, target client.Reader) error {
	reader, err := noreplacement.PivotWorkloadReaderFromEnvironment()
	if err != nil || reader == nil {
		return err
	}
	return guards.SetProtectedPivot(target, reader, os.Getenv("BYOH_PIVOT_IMPORT_USER"), os.Getenv("BYOH_PIVOT_HOST_USER"))
}
