// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"reflect"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// ⚠️ storeDeps is the one struct in this repo whose omission the compiler cannot
// catch: every field is an interface, so leaving one out of createStoreDeps'
// literal compiles clean and fails only at runtime. On 2026-11-30 it was `tasks`
// — the watcher was handed the zero value and panicked on the first write into
// `25 Tasks/`, crash-looping the board every 30 s. This spec iterates the
// returned struct instead of naming its fields, so a sixth field added and
// forgotten in the literal turns the suite red rather than the fleet down.
var _ = Describe("createStoreDeps", func() {
	It("returns every dependency non-nil", func() {
		ctx := context.Background()

		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		defer func() { Expect(db.Close()).To(BeNil()) }()

		// ⚠️ Liveness is "off" so the spec never touches a session registry, and the
		// heartbeat window is set because the store parses it — an application built
		// by hand carries the struct's zero values, not the flag defaults.
		app := &application{
			SessionLiveness:           "off",
			HeartbeatWindow:           "15m",
			SessionHeartbeatRetention: "168h",
			DataDir:                   GinkgoT().TempDir(),
		}
		tasks := pkg.NewVaultAPITaskIndex(
			ctx, emptyVaultClient{}, "", libtime.NewCurrentDateTime(),
		)

		deps, err := app.createStoreDeps(ctx, db, tasks)
		Expect(err).To(BeNil())

		value := reflect.ValueOf(deps)
		typ := value.Type()
		for i := 0; i < value.NumField(); i++ {
			field := value.Field(i)
			switch field.Kind() {
			case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
				reflect.Pointer, reflect.Slice:
				Expect(field.IsNil()).To(BeFalse(),
					"storeDeps.%s is nil — it is missing from createStoreDeps' literal",
					typ.Field(i).Name)
			}
		}
	})
})
