package keyproof

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// Reference values computed by the service's implementation of the same
// scheme. If these change, nodes and the service no longer agree.
const (
	vecKey     = "sk-prov-0123456789abcdef0123456789abcdef0123456789abcdef"
	vecKeyID   = "33afcf848618bb0bd57676aa725b1736"
	vecNonce   = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	vecNode    = "node-abc"
	vecWSProof = "bQnLnm8FX7GLGRfDzJdaCxniXIgBqosI87pLGcZNBhEMsTiA0PPvr3TeQC55g7-1WfMovcjfjTs"

	vecTS        = int64(1798830000)
	vecPutCtx    = "http|1798830000|PUT|/api/v1/provider/me?x=1|b4ce80166bd657658386b68af3498254ba962db6fb40de906667ecde15c71d34"
	vecPutProof  = "xO0RSlO87CUiTsfrkfvLn0-hhFlnOPL0kFF-9k4YI_VW7FSZIXBHFoSDFj2zSV5qevo2MrGArys"
	vecGetCtx    = "http|1798830000|GET|/api/v1/provider/status|e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	vecGetProof  = "lKZIr-2Vv68rhtnGxrhH9GhiqldXi7MXYXLRlCd4T2iDHFw-Op9wL7qTB3doFx1jMCDjzqjUi3w"
	vecLongKey   = "sk-prov-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_abcdefghijklmnop"
	vecLongID    = "73f7c709cd4bf5d033d10d5b83b83e7c"
	vecLongProof = "6TrLLa6Z_HzAzetAcCBiBWRQvzXv1XXHeeq0w2s3jH6QzykYSyAFm3kR_59jVGsfypLE1D4I3wnaxyfQkSL_obAjLeOvHM1Ghv1bF1UBeXpC0sALC2u0cg"
)

func TestReferenceVectors(t *testing.T) {
	if got := KeyID(vecKey); got != vecKeyID {
		t.Errorf("KeyID = %s, want %s", got, vecKeyID)
	}
	if got := Seal(vecKey, RegisterContext(vecNonce, vecNode)); got != vecWSProof {
		t.Errorf("register proof = %s, want %s", got, vecWSProof)
	}
	if got := RequestContext(vecTS, "put", "/api/v1/provider/me?x=1", []byte(`{"description":"x"}`)); got != vecPutCtx {
		t.Errorf("PUT context = %s, want %s", got, vecPutCtx)
	}
	if got := Seal(vecKey, vecPutCtx); got != vecPutProof {
		t.Errorf("PUT proof = %s, want %s", got, vecPutProof)
	}
	if got := RequestContext(vecTS, "GET", "/api/v1/provider/status", nil); got != vecGetCtx {
		t.Errorf("GET context = %s, want %s", got, vecGetCtx)
	}
	if got := Seal(vecKey, vecGetCtx); got != vecGetProof {
		t.Errorf("GET proof = %s, want %s", got, vecGetProof)
	}
	// A key longer than one keystream block.
	if got := KeyID(vecLongKey); got != vecLongID {
		t.Errorf("long KeyID = %s, want %s", got, vecLongID)
	}
	if got := Seal(vecLongKey, RegisterContext(vecNonce, vecNode)); got != vecLongProof {
		t.Errorf("long proof = %s, want %s", got, vecLongProof)
	}
}

func TestAuthorizationHeaderByMode(t *testing.T) {
	now := time.Unix(vecTS, 0)
	got := AuthorizationHeader(ModeProof, vecKey, "GET", "/api/v1/provider/status", nil, now)
	want := "SwanKey id=" + vecKeyID + ", ts=1798830000, proof=" + vecGetProof
	if got != want {
		t.Errorf("proof header = %q, want %q", got, want)
	}
	if strings.Contains(got, vecKey) || strings.Contains(got, "sk-prov-") {
		t.Error("a proof header contains the key")
	}
	if got := AuthorizationHeader(ModeSend, vecKey, "GET", "/x", nil, now); got != "Bearer "+vecKey {
		t.Errorf("send header = %q", got)
	}
}

// A proof made for one request must not be the proof of another.
func TestProofIsBoundToTheRequest(t *testing.T) {
	now := time.Unix(vecTS, 0)
	base := AuthorizationHeader(ModeProof, vecKey, "PUT", "/api/v1/provider/me", []byte(`{"a":1}`), now)
	for name, other := range map[string]string{
		"method": AuthorizationHeader(ModeProof, vecKey, "GET", "/api/v1/provider/me", []byte(`{"a":1}`), now),
		"path":   AuthorizationHeader(ModeProof, vecKey, "PUT", "/api/v1/provider/me?x=1", []byte(`{"a":1}`), now),
		"body":   AuthorizationHeader(ModeProof, vecKey, "PUT", "/api/v1/provider/me", []byte(`{"a":2}`), now),
		"time":   AuthorizationHeader(ModeProof, vecKey, "PUT", "/api/v1/provider/me", []byte(`{"a":1}`), now.Add(time.Second)),
	} {
		if other == base {
			t.Errorf("changing the %s did not change the proof", name)
		}
	}
}

func TestSignUsesPathAndQueryAsSent(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://example.test/api/v1/provider/status?a=1&b=2", nil)
	Sign(req, ModeProof, vecKey, nil)
	h := req.Header.Get("Authorization")
	if !strings.HasPrefix(h, "SwanKey id="+vecKeyID+", ts=") || strings.Contains(h, vecKey) {
		t.Fatalf("Authorization = %q", h)
	}
	Sign(req, ModeSend, vecKey, nil)
	if req.Header.Get("Authorization") != "Bearer "+vecKey {
		t.Fatalf("send mode Authorization = %q", req.Header.Get("Authorization"))
	}
}

func TestNormalizeMode(t *testing.T) {
	for in, want := range map[string]string{"": ModeProof, "proof": ModeProof, " Proof ": ModeProof, "send": ModeSend, "SEND": ModeSend} {
		if got, err := NormalizeMode(in); err != nil || got != want {
			t.Errorf("NormalizeMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := NormalizeMode("bearer"); err == nil {
		t.Error("an unknown mode was accepted")
	}
}
