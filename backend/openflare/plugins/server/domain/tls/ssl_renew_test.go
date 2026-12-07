// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package tls

import (
	"context"
	"testing"
	"time"

	"Wavelet/openflare/plugins/server/kernel/model"
	"Wavelet/openflare/plugins/server/kernel/repository"
	"Wavelet/openflare/plugins/server/kernel/runtimeconfig"
	oftask "Wavelet/openflare/plugins/server/kernel/task"
	"Wavelet/openflare/plugins/server/kernel/testhelper"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSSLRenewTestDB(t *testing.T) func() {
	t.Helper()

	_, _, cleanup := testhelper.SetupTestEnvironment(t)
	require.NoError(t, repository.DB(context.Background()).AutoMigrate(&model.TLSCertificate{}, &model.TaskExecution{}))
	previous := runtimeconfig.Get()
	runtimeconfig.SetSessionSecret("test_session_secret_for_ssl_renew")
	oftask.SetService(&testhelper.NoopTaskService{})
	return func() {
		runtimeconfig.Set(previous)
		cleanup()
	}
}

func TestRunSSLRenewJobTriggersDueCertificates(t *testing.T) {
	cleanup := setupSSLRenewTestDB(t)
	defer cleanup()
	ctx := context.Background()

	restore := SetObtainCertificateFuncForTest(func(ctx context.Context, cert *model.TLSCertificate) error {
		return nil
	})
	defer restore()

	now := time.Now().UTC()
	due := &cpcert.TLSCertificate{
		Name:          "due-cert",
		Provider:      "acme",
		AutoRenew:     true,
		ApplyStatus:   "ready",
		PrimaryDomain: "due.example.com",
		CertPEM:       " ",
		KeyPEM:        " ",
		NotAfter:      now.Add(2 * 24 * time.Hour),
	}
	fresh := &cpcert.TLSCertificate{
		Name:          "fresh-cert",
		Provider:      "acme",
		AutoRenew:     true,
		ApplyStatus:   "ready",
		PrimaryDomain: "fresh.example.com",
		CertPEM:       " ",
		KeyPEM:        " ",
		NotAfter:      now.Add(30 * 24 * time.Hour),
	}
	require.NoError(t, cpcert.CreateCertificate(ctx, due))
	require.NoError(t, cpcert.CreateCertificate(ctx, fresh))

	require.NoError(t, RunSSLRenewJob(ctx))

	renewed, err := cpcert.GetCertificateByID(ctx, due.ID)
	require.NoError(t, err)
	assert.Equal(t, "applying", renewed.ApplyStatus)

	unchanged, err := cpcert.GetCertificateByID(ctx, fresh.ID)
	require.NoError(t, err)
	assert.Equal(t, "ready", unchanged.ApplyStatus)
}
