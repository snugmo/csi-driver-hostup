// SPDX-License-Identifier: Apache-2.0
//
// Volume identity: token derivation, volumeHandle encoding, and the
// verify-before-write identity check. HostUp volume IDs can be reused after
// deletion (confirmed 2026-12-18), so the driver never trusts an ID alone.
// Every volume we manage carries a PVC-derived identity token embedded in its
// HostUp volume name, and the CSI volumeHandle carries both the ID and the
// token so a swapped record is detectable on the next read.
package driver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
)

// handleSep separates the HostUp volume ID from the identity token inside a
// CSI volumeHandle. Neither HostUp IDs (vol_…, alphanumeric + underscore) nor
// tokens (sanitized to [a-z0-9._-]) contain this character, so splitting on
// the first occurrence is unambiguous.
const handleSep = "|"

// errIdentityMismatch indicates the volume found at a given HostUp ID does not
// carry the expected identity token — i.e. the ID was reused or the record was
// swapped. Callers must never mutate or delete such a volume.
var errIdentityMismatch = errors.New("hostup volume identity mismatch")

// deriveToken produces the immutable identity token for a CSI volume name.
// CSI volume names are of the form pvc-<uuid> (DNS-1125 subdomain safe), so
// this is normally identity; the sanitization is defensive so the token is
// always a valid HostUp volume name.
func deriveToken(csiName string) string {
	var b strings.Builder
	b.Grow(len(csiName))
	for _, r := range strings.ToLower(csiName) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	tok := strings.Trim(b.String(), "-.")
	if len(tok) > 63 {
		tok = strings.Trim(tok[:63], "-.")
	}
	if tok == "" {
		tok = "csi-volume"
	}
	return tok
}

// makeHandle builds the CSI volumeHandle from a HostUp volume ID and identity
// token.
func makeHandle(hostupID, token string) string {
	return hostupID + handleSep + token
}

// parseHandle splits a CSI volumeHandle into its HostUp volume ID and identity
// token. It rejects handles that do not carry both parts.
func parseHandle(handle string) (hostupID, token string, err error) {
	hostupID, token, ok := strings.Cut(handle, handleSep)
	if !ok || hostupID == "" || token == "" {
		return "", "", fmt.Errorf("malformed CSI volumeHandle %q", handle)
	}
	return hostupID, token, nil
}

// verifyIdentity fetches the volume at hostupID and confirms it still carries
// the expected identity token. It returns the volume on a match. A mismatch
// (reused ID / swapped record) is wrapped in errIdentityMismatch; callers must
// treat it as "do not act on this volume".
func (d *Driver) verifyIdentity(ctx context.Context, hostupID, token string) (*api.Volume, error) {
	vol, err := d.client.GetVolume(ctx, hostupID)
	if err != nil {
		return nil, err
	}
	if vol.Name != token {
		return nil, fmt.Errorf("%w: volume %s has name %q, want token %q",
			errIdentityMismatch, hostupID, vol.Name, token)
	}
	return vol, nil
}
