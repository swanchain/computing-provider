// Package keyproof lets a node prove it holds its provider API key without
// sending the key.
//
// The key stays on the node. What crosses the network is a key id and a proof
// that is valid for one connection or one request only, so a copy of the
// traffic is not a copy of the key.
//
//	key_hash  = SHA-256(key)
//	key_id    = first 32 hex chars of SHA-256("swan-provider-key-id-v1:" + hex(key_hash))
//	stream(i) = HMAC-SHA256(key_hash, "swan-provider-key-proof-v1|" + context + "|" + i)
//	proof     = base64url_nopad(key XOR stream)
package keyproof

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	idLabel    = "swan-provider-key-id-v1:"
	proofLabel = "swan-provider-key-proof-v1|"
	idLen      = 32

	// Scheme is the Authorization scheme of a request that proves a key.
	Scheme = "SwanKey"
)

// Auth modes for the provider API key.
const (
	// ModeProof proves the key; the key is never sent. The default.
	ModeProof = "proof"
	// ModeSend sends the key itself. Only for a service that does not
	// support proofs.
	ModeSend = "send"
)

// NormalizeMode maps a configured value to a mode. Empty means the default.
func NormalizeMode(v string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ModeProof:
		return ModeProof, nil
	case ModeSend:
		return ModeSend, nil
	}
	return "", fmt.Errorf("invalid KeyAuthMode %q: use %q or %q", v, ModeProof, ModeSend)
}

// ModeEnv overrides the configured mode.
const ModeEnv = "INFERENCE_KEY_AUTH_MODE"

// ResolveMode returns the mode in effect: the environment override if set,
// otherwise the configured value. A value that is not a mode resolves to
// proving the key, so a typo can never cause the key to be sent.
func ResolveMode(configured string) string {
	if v := strings.TrimSpace(os.Getenv(ModeEnv)); v != "" {
		configured = v
	}
	mode, err := NormalizeMode(configured)
	if err != nil {
		return ModeProof
	}
	return mode
}

// IsProviderKey reports whether token is a provider API key (as opposed to
// an account session token, which is sent as a bearer token as before).
func IsProviderKey(token string) bool {
	return strings.HasPrefix(token, "sk-prov-")
}

func keyHash(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// KeyID is the public identifier of a key. It names the key in a proof and
// reveals neither the key nor its hash.
func KeyID(key string) string {
	sum := sha256.Sum256([]byte(idLabel + hex.EncodeToString(keyHash(key))))
	return hex.EncodeToString(sum[:])[:idLen]
}

// Seal returns the proof of key for one context.
func Seal(key, context string) string {
	secret := keyHash(key)
	raw := []byte(key)
	stream := make([]byte, 0, len(raw)+sha256.Size)
	for i := 0; len(stream) < len(raw); i++ {
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(proofLabel + context + "|" + strconv.Itoa(i)))
		stream = mac.Sum(stream)
	}
	sealed := make([]byte, len(raw))
	for i := range raw {
		sealed[i] = raw[i] ^ stream[i]
	}
	return base64.RawURLEncoding.EncodeToString(sealed)
}

// RegisterContext is the context of a WebSocket register proof: the
// challenge the service issued on this connection, and the node registering.
func RegisterContext(nonce, nodeID string) string {
	return "ws-register|" + nonce + "|" + nodeID
}

// RequestContext is the context of an HTTP request proof. requestURI is the
// path and query exactly as sent; body is the exact bytes sent (nil for none).
func RequestContext(timestamp int64, method, requestURI string, body []byte) string {
	sum := sha256.Sum256(body)
	return "http|" + strconv.FormatInt(timestamp, 10) + "|" + strings.ToUpper(method) + "|" + requestURI + "|" + hex.EncodeToString(sum[:])
}

// AuthorizationHeader returns the Authorization value for one request.
// In ModeSend it is the key itself; otherwise a proof bound to this request
// and to now. Each proof is accepted once, so call it per request.
func AuthorizationHeader(mode, key, method, requestURI string, body []byte, now time.Time) string {
	if mode == ModeSend {
		return "Bearer " + key
	}
	ts := now.Unix()
	return fmt.Sprintf("%s id=%s, ts=%d, proof=%s", Scheme, KeyID(key), ts, Seal(key, RequestContext(ts, method, requestURI, body)))
}

// Sign sets the Authorization header of req for the provider key. body must
// be the bytes the request will send (nil when it has none).
func Sign(req *http.Request, mode, key string, body []byte) {
	req.Header.Set("Authorization", AuthorizationHeader(mode, key, req.Method, req.URL.RequestURI(), body, time.Now()))
}
