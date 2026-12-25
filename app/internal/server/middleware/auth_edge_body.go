//go:build linux

package middleware

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
)

// A signing proxy can bind the body of a write inside the signed nonce:
// "<anything>.b1.<43 characters>" is the unpadded base64url SHA-256 of the raw
// body, up to one MiB. Any other nonce states no digest (a read, or a streamed
// or larger body, marked ".s1").
const (
	boundEdgeBodyMarker       = ".b1."
	boundEdgeBodyDigestLength = 43
	maxBoundEdgeBodyBytes     = 1 << 20
)

var errEdgeBodyMismatch = errors.New("edge_signature_body_mismatch")

// verifyBoundEdgeBody compares the body with the digest in a verified nonce
// and hands the complete body on through r.Body.
func verifyBoundEdgeBody(r *http.Request, nonce string) error {
	marker := strings.LastIndex(nonce, boundEdgeBodyMarker)
	if marker < 0 {
		return nil
	}
	want := nonce[marker+len(boundEdgeBodyMarker):]
	if len(want) != boundEdgeBodyDigestLength || r.ContentLength > maxBoundEdgeBodyBytes {
		return errEdgeBodyMismatch
	}
	var body []byte
	if r.Body != nil {
		read, err := io.ReadAll(io.LimitReader(r.Body, maxBoundEdgeBodyBytes+1))
		if err != nil || len(read) > maxBoundEdgeBodyBytes {
			return errEdgeBodyMismatch
		}
		body = read
		r.Body = struct {
			io.Reader
			io.Closer
		}{bytes.NewReader(body), r.Body}
	}
	if digest := sha256.Sum256(body); base64.RawURLEncoding.EncodeToString(digest[:]) != want {
		return errEdgeBodyMismatch
	}
	return nil
}
