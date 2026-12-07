// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

// Package cloudflare reconciles OpenFlare DNS pointing groups.
package cloudflare

import "github.com/Rain-kl/OpenFlare/internal/openflare/dnsprovider"

	"Wavelet/pkg/httppool"
)

var (
	// NewHTTPClient creates the Cloudflare adapter.
	NewHTTPClient = dnsprovider.NewHTTPClient
	// WithBaseURL overrides the Cloudflare API endpoint.
	WithBaseURL = dnsprovider.WithBaseURL
	// WithHTTPClient overrides the Cloudflare HTTP client.
	WithHTTPClient = dnsprovider.WithHTTPClient
)
