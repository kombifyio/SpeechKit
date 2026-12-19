package netsec

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/kombifyio/SpeechKit/internal/dataprofilev1"
)

// DataProfileEU reports whether the request context carries the EU data
// profile.
func DataProfileEU(ctx context.Context) bool {
	profile, ok := dataprofile.FromContext(ctx)
	return ok && profile.EU()
}

// EUVoiceProfileError returns an error when an EU profile would run a cloud
// voice under a zero-retention setting, and nil otherwise.
func EUVoiceProfileError(ctx context.Context) error {
	profile, ok := dataprofile.FromContext(ctx)
	if ok && profile.EU() && profile.Zero() {
		return fmt.Errorf("%s: EU voice with zero retention is not qualified", dataprofile.ReasonProcessorIneligible)
	}
	return nil
}

// EUVoiceClient clones client and restricts redirects to the original HTTPS
// host, so a regional voice provider cannot redirect egress elsewhere.
func EUVoiceClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	clone := *client
	previous := client.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 || len(via) >= 10 || !strings.EqualFold(req.URL.Scheme, "https") || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			return fmt.Errorf("netsec: regional voice redirect rejected")
		}
		if previous != nil {
			if err := previous(req, via); err != nil {
				return err
			}
			if !strings.EqualFold(req.URL.Scheme, "https") || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return fmt.Errorf("netsec: regional voice redirect rejected")
			}
		}
		return nil
	}
	return &clone
}
