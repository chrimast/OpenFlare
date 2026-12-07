// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"Wavelet/pkg/buildinfo"
	"strings"
	"testing"
)

func TestFormatStartupBanner(t *testing.T) {
	previousVersion := buildinfo.Version
	previousBuildTime := buildinfo.BuildTime
	t.Cleanup(func() {
		buildinfo.Version = previousVersion
		buildinfo.BuildTime = previousBuildTime
	})

	buildinfo.Version = "v3.2.1"
	buildinfo.BuildTime = "2026-07-13T08:00:00Z"

	banner := formatStartupBanner(startupState{
		mode:           "API",
		listensForHTTP: true,
		env:            "production",
		addr:           ":3000",
	})

	for _, want := range []string{
		"OpenFlare v3.2.1",
		"Environment: production",
		"Build time:  2026-07-13T08:00:00Z",
		"Listening:   http://:3000",
		"Mode:        API",
	} {
		if !strings.Contains(banner, want) {
			t.Errorf("banner missing %q:\n%s", want, banner)
		}
	}
	if strings.Contains(banner, "Demo Mode:") {
		t.Errorf("banner unexpectedly includes Demo Mode when disabled:\n%s", banner)
	}

	config.Config.DemoMode = true
	demoBanner := formatStartupBanner(startupState{
		mode:           "API",
		listensForHTTP: true,
	})
	if !strings.Contains(demoBanner, "Demo Mode:   enabled (read-only whitelist)") {
		t.Errorf("demoBanner missing Demo Mode line:\n%s", demoBanner)
	}
}
