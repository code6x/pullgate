package verifysigstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

// TrustedRoot is the part of a Sigstore trusted root that is read: the
// transparency logs and the certificate authorities, each with the time
// it was valid.
type TrustedRoot struct {
	MediaType string `json:"mediaType"`
	Tlogs     []struct {
		BaseURL   string `json:"baseUrl"`
		PublicKey struct {
			RawBytes []byte   `json:"rawBytes"`
			ValidFor validity `json:"validFor"`
		} `json:"publicKey"`
		LogID struct {
			KeyID []byte `json:"keyId"`
		} `json:"logId"`
	} `json:"tlogs"`
	CertificateAuthorities []struct {
		URI       string `json:"uri"`
		CertChain struct {
			Certificates []rawBytes `json:"certificates"`
		} `json:"certChain"`
		ValidFor validity `json:"validFor"`
	} `json:"certificateAuthorities"`
}

type validity struct {
	Start *time.Time `json:"start"`
	End   *time.Time `json:"end"`
}

// covers says whether t is in the time: a key or an authority with no
// start is never valid; one with no end still is.
func (v validity) covers(t time.Time) bool {
	return v.Start != nil && !t.Before(*v.Start) && (v.End == nil || !t.After(*v.End))
}

// LoadTrustedRoot reads the trusted root file p: one JSON object, or
// several (one a line, as "gh attestation trusted-root" prints them).
// The file must be a regular file that only the plugin's user or root
// can change, in folders that only they can change.
func LoadTrustedRoot(p string) ([]TrustedRoot, error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return nil, fmt.Errorf("trusted_root %q is not a clean absolute path; fix the setting trusted_root", p)
	}
	if err := checkRootFile(p); err != nil {
		return nil, fmt.Errorf("the trusted root: %w. Fix: as root, write it with gh attestation trusted-root > %s (see DESIGN.md section 29)", err, p)
	}
	b, err := readLimited(p, maxRoot)
	if err != nil {
		return nil, fmt.Errorf("the trusted root: %w", err)
	}
	return ParseTrustedRoot(b)
}

// ParseTrustedRoot reads one or more trusted roots from b.
func ParseTrustedRoot(b []byte) ([]TrustedRoot, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	var out []TrustedRoot
	for {
		var r TrustedRoot
		err := dec.Decode(&r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the trusted root is not JSON: %w", err)
		}
		if !strings.HasPrefix(r.MediaType, "application/vnd.dev.sigstore.trustedroot") {
			return nil, fmt.Errorf("the trusted root has the media type %q, not a Sigstore trusted root", r.MediaType)
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, errors.New("the trusted root file is empty")
	}
	return out, nil
}
