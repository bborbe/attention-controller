// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"path/filepath"
	"strings"

	libhttp "github.com/bborbe/http"
	"github.com/bborbe/run"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// addAttentionStoreAPIListener registers the second, cluster-reachable listener
// serving the business API behind a bearer token.
//
// ⚠️ An empty address or an empty token disables the listener, and both are
// supported configurations rather than degenerate ones: the store then serves
// exactly as it does today. The disable is logged rather than silent, so a
// client that stops reaching the store is traceable to the setting that disabled
// it instead of to a bug.
//
// ⚠️ The check is fail-closed: an unset token never falls back to serving the
// API unauthenticated on a non-loopback address. Both checks return before any
// runner.Add, so neither an unconfigured host nor a host with no token binds
// anything.
func (a *application) addAttentionStoreAPIListener(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
) error {
	if a.AttentionStoreListen == "" {
		glog.Warningf("attention store api listener disabled (attention-store-listen is empty)")
		return nil
	}
	if a.AttentionStoreToken == "" {
		glog.Warningf("attention store api listener disabled (attention-store-token is empty)")
		return nil
	}
	glog.V(2).Infof("starting attention store api server listen on %s", a.AttentionStoreListen)
	runner.Add(ctx, libhttp.NewServer(
		a.AttentionStoreListen,
		a.createAttentionStoreAPIHandler(store, claims, a.AttentionStoreToken),
	).Run)
	return nil
}

// vaultName resolves the vault-api name of the vault at vaultDir.
//
// ⚠️ The configured value wins, and the base name is only a convenience. The
// same vault is reachable through a `Personal` symlink while vault-api knows it
// as `private-personal`, so a base-name-only rule would silently read a vault
// name vault-api has never indexed — and an empty answer there looks exactly
// like an empty vault.
func vaultName(vaultDir, configured string) string {
	if name := strings.TrimSpace(configured); name != "" {
		return name
	}
	trimmed := strings.TrimRight(strings.TrimSpace(vaultDir), string(filepath.Separator))
	if trimmed == "" {
		return ""
	}
	return filepath.Base(trimmed)
}
