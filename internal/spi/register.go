package spi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RegisterOptions controls descriptor registration and isolated-home safety guards.
type RegisterOptions struct {
	EnvLookup EnvLookup
	Force     bool
}

// ShouldSkipRegistration guards against isolated test HARNESS_ROUTER_HOME runs clobbering
// the user's global ~/.config/harness-spi/ directory when HARNESS_SPI_HOME is not overridden.
func ShouldSkipRegistration(opts RegisterOptions) (bool, string) {
	lookup := opts.EnvLookup
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if opts.Force {
		return false, ""
	}
	if force, ok := lookup("HARNESS_ROUTER_FORCE_SPI_REGISTER"); ok && force == "1" {
		return false, ""
	}
	routerHome, hasRouterHome := lookup("HARNESS_ROUTER_HOME")
	spiHome, hasSPIHome := lookup("HARNESS_SPI_HOME")
	xdgHome, hasXDG := lookup("XDG_CONFIG_HOME")
	if hasRouterHome && strings.TrimSpace(routerHome) != "" &&
		(!hasSPIHome || strings.TrimSpace(spiHome) == "") &&
		(!hasXDG || strings.TrimSpace(xdgHome) == "") {
		return true, "isolated-router-home-without-spi-home"
	}
	return false, ""
}

// RegisterProvider writes a validated ProviderDescriptor atomically to <spiHome>/contracts/<contract>/providers/<id>.json.
func RegisterProvider(desc ProviderDescriptor, opts RegisterOptions) (RegisterResult, error) {
	if skip, reason := ShouldSkipRegistration(opts); skip {
		return RegisterResult{OK: true, Skipped: true, Reason: reason}, nil
	}
	if !IsValidContractID(desc.Contract) {
		return RegisterResult{}, fmt.Errorf("invalid contract ID %q", desc.Contract)
	}
	if !IsValidProviderID(desc.ID) {
		return RegisterResult{}, fmt.Errorf("invalid provider ID %q", desc.ID)
	}
	if desc.SPIVersion == "" {
		desc.SPIVersion = Version
	}
	if desc.ContractVersion == "" {
		desc.ContractVersion = ChannelToDefaultVersion(desc.Contract)
	}
	if !MatchesChannel(desc.Contract, desc.ContractVersion) {
		return RegisterResult{}, fmt.Errorf("contractVersion %q does not match channel %q", desc.ContractVersion, desc.Contract)
	}
	if desc.Enabled == nil {
		enabled := true
		desc.Enabled = &enabled
	}
	if desc.Metadata == nil {
		desc.Metadata = &ProviderMetadata{}
	}
	if desc.Metadata.RegisteredAt == "" {
		desc.Metadata.RegisteredAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	resolver := NewPathResolver(opts.EnvLookup)
	dir, err := resolver.ProvidersDir(desc.Contract)
	if err != nil {
		return RegisterResult{}, err
	}
	file := filepath.Join(dir, desc.ID+".json")
	if err := WriteJSONAtomic(file, desc); err != nil {
		return RegisterResult{}, err
	}
	return RegisterResult{OK: true, File: file}, nil
}
