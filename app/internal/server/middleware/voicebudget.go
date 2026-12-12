//go:build linux

package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	VoiceBudgetReservationHeader = "X-Edge-Voice-Budget-Reservation"
	VoiceBudgetExpiresAtHeader   = "X-Edge-Voice-Budget-Expires-At"
	VoiceBudgetHMACHeader        = "X-Edge-Voice-Budget-Hmac"
	VoiceBudgetReceiptHeader     = "X-Edge-Voice-Budget-Receipt"
	// VoiceBudgetActivationHeader marks a prepared admission that holds no
	// minutes yet: SpeechKit activates it when the conversation starts. Its
	// only value is "deferred", and it is covered by the budget HMAC (v3).
	VoiceBudgetActivationHeader = "X-Edge-Voice-Budget-Activation"
)

type VoiceBudget struct {
	ReservationID string
	ExpiresAt     int64
	ReceiptToken  string `json:"-"`
	// Deferred is a prepared admission: ExpiresAt bounds the window in which
	// the conversation may start, and no minutes are held until Cloud activates
	// the reservation (voiceagent budget activation).
	Deferred bool
	// Grace mirrors wssession.VoiceBudget.Grace and is never read from a
	// request: the edge can only reserve, so a verified budget is never a
	// fail-open one. The field exists so the verified struct stays convertible
	// to the session budget the server issues its grace window with
	// (D-2026-12-09-02).
	Grace bool
}

type voiceBudgetCtxKey struct{}

func VoiceBudgetFromContext(ctx context.Context) VoiceBudget {
	budget, _ := ctx.Value(voiceBudgetCtxKey{}).(VoiceBudget)
	return budget
}

func verifiedVoiceBudgetFromRequest(r *http.Request, id Identity, secret string) (VoiceBudget, bool, error) {
	reservation := strings.TrimSpace(r.Header.Get(VoiceBudgetReservationHeader))
	expiry := strings.TrimSpace(r.Header.Get(VoiceBudgetExpiresAtHeader))
	presented := strings.TrimSpace(r.Header.Get(VoiceBudgetHMACHeader))
	receipt := r.Header.Get(VoiceBudgetReceiptHeader)
	activation := r.Header.Get(VoiceBudgetActivationHeader)
	if reservation == "" && expiry == "" && presented == "" && len(r.Header.Values(VoiceBudgetReceiptHeader)) == 0 && len(r.Header.Values(VoiceBudgetActivationHeader)) == 0 {
		return VoiceBudget{}, false, nil
	}
	if reservation == "" || len(reservation) > 128 || strings.ContainsAny(reservation, "\r\n") || presented == "" || secret == "" {
		return VoiceBudget{}, true, errors.New("incomplete voice budget")
	}
	if !edgeTimestampFresh(strings.TrimSpace(r.Header.Get("X-Edge-Auth-Ts")), time.Now()) {
		return VoiceBudget{}, true, errors.New("voice budget requires fresh edge authentication")
	}
	expiresAt, err := strconv.ParseInt(expiry, 10, 64)
	now := time.Now().Unix()
	if err != nil || strconv.FormatInt(expiresAt, 10) != expiry || expiresAt <= now || expiresAt > now+14400 {
		return VoiceBudget{}, true, errors.New("invalid voice budget deadline")
	}
	// The caller identity has already passed the base edge HMAC. The
	// budget overlay is independent of registered-agent credentials.
	parts := []string{"speechkit.voice_budget.v1", id.UserID, id.OrgID, reservation, expiry}
	if len(r.Header.Values(VoiceBudgetReceiptHeader)) > 0 {
		encodedReceipt := strings.TrimPrefix(receipt, "vc1.")
		decoded, decodeErr := base64.RawURLEncoding.Strict().DecodeString(encodedReceipt)
		if decodeErr != nil || len(decoded) != 32 || len(encodedReceipt) != 43 || len(r.Header.Values(VoiceBudgetReceiptHeader)) != 1 {
			return VoiceBudget{}, true, errors.New("invalid voice reservation receipt")
		}
		parts[0] = "speechkit.voice_budget.v2"
		parts = append(parts, receipt)
	}
	// A deferred admission is signed under its own version, so a Gateway
	// cannot be tricked into holding minutes the edge never reserved, and a
	// prepared admission cannot be replayed as an immediate one.
	deferred := len(r.Header.Values(VoiceBudgetActivationHeader)) > 0
	if deferred {
		if len(r.Header.Values(VoiceBudgetActivationHeader)) != 1 || activation != "deferred" || len(r.Header.Values(VoiceBudgetReceiptHeader)) != 1 {
			return VoiceBudget{}, true, errors.New("invalid voice budget activation")
		}
		parts[0] = "speechkit.voice_budget.v3"
		parts = append(parts, activation)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strings.Join(parts, "\n")))
	if !hmacEqual([]byte(presented), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return VoiceBudget{}, true, errors.New("invalid voice budget signature")
	}
	return VoiceBudget{ReservationID: reservation, ExpiresAt: expiresAt, ReceiptToken: receipt, Deferred: deferred}, true, nil
}
