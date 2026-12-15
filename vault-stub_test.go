// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// emptyVaultClient is the vault-api client a spec uses when it needs a task
// index but no vault: every list is empty, so the index serves nothing and the
// spec makes no HTTP call.
type emptyVaultClient struct{}

// ListTasks implements vaultapi.Client.
func (emptyVaultClient) ListTasks(
	context.Context, vaultapi.TaskFilter,
) ([]vaultapi.TaskItem, error) {
	return nil, nil
}

// GetTask implements vaultapi.Client.
func (emptyVaultClient) GetTask(context.Context, string) (vaultapi.TaskDocument, error) {
	return vaultapi.TaskDocument{}, nil
}

// ListGoals implements vaultapi.Client.
func (emptyVaultClient) ListGoals(context.Context) ([]vaultapi.GoalItem, error) {
	return nil, nil
}

// ListTopics implements vaultapi.Client.
func (emptyVaultClient) ListTopics(context.Context) ([]vaultapi.TopicItem, error) {
	return nil, nil
}

// GetPage implements vaultapi.Client.
func (emptyVaultClient) GetPage(context.Context, string, string) (vaultapi.PageDocument, error) {
	return vaultapi.PageDocument{}, nil
}
