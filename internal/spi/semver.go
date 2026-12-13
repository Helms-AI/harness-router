package spi

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	semverRE = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)
)

// Semver represents a parsed Semantic Version 2.0.0 tuple.
type Semver struct {
	Major int
	Minor int
	Patch int
	Pre   []string
}

// ParseSemver parses a SemVer 2.0.0 string.
func ParseSemver(raw string) (Semver, bool) {
	m := semverRE.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return Semver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	minV, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return Semver{}, false
	}
	var pre []string
	if m[4] != "" {
		pre = strings.Split(m[4], ".")
	}
	return Semver{Major: maj, Minor: minV, Patch: pat, Pre: pre}, true
}

// ChannelToDefaultVersion returns the default SemVer for a contract's Option C epoch channel.
func ChannelToDefaultVersion(contractID string) string {
	at := strings.LastIndex(contractID, "@")
	if at < 0 {
		return "1.0.0"
	}
	epoch := contractID[at+1:]
	if strings.HasPrefix(epoch, "0.") {
		return epoch + ".0"
	}
	return epoch + ".0.0"
}

// MatchesChannel verifies that version satisfies the contract's Option C epoch channel (@1 or @0.1).
func MatchesChannel(contractID, version string) bool {
	sv, ok := ParseSemver(version)
	if !ok {
		return false
	}
	at := strings.LastIndex(contractID, "@")
	if at < 0 {
		return false
	}
	epoch := contractID[at+1:]
	if strings.HasPrefix(epoch, "0.") {
		minor, err := strconv.Atoi(strings.TrimPrefix(epoch, "0."))
		return err == nil && sv.Major == 0 && sv.Minor == minor
	}
	major, err := strconv.Atoi(epoch)
	return err == nil && sv.Major == major
}
