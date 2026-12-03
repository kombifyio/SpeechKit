package google

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"os"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	speech "cloud.google.com/go/speech/apiv2"
	"cloud.google.com/go/speech/apiv2/speechpb"
	"google.golang.org/api/option"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
)

// Default environment-variable names for Google credentials. A host may
// override the JSON and file names through SetStreamingCredentialEnvs.
// Ambient discovery is a process-level opt-in.
const (
	envGoogleSTTAPIKey          = "SPEECHKIT_GOOGLE_STT_API_KEY"
	envGoogleSTTCredentialsJSON = "SPEECHKIT_GOOGLE_STT_CREDENTIALS_JSON"
	envGoogleSTTCredentials     = "SPEECHKIT_GOOGLE_STT_CREDENTIALS"
	envGoogleApplicationCreds   = "GOOGLE_APPLICATION_CREDENTIALS"
	envGoogleCloudSTTAPIKey     = "GOOGLE_CLOUD_STT_API_KEY"
	envGoogleLegacySTTAPIKey    = "GOOGLE_STT_API_KEY"
)

// Upper bounds for the LINEAR16 decoding config. They sit far above any rate
// or channel count an audio stream carries and only keep the int32 proto
// fields from wrapping.
const (
	maxGoogleSampleRateHz = 384000
	maxGoogleChannels     = 8
)

// googleSTTScope is the OAuth scope required for Cloud Speech-to-Text.
const googleSTTScope = "https://www.googleapis.com/auth/cloud-platform"

// StartSpeakerStream opens a Google Cloud Speech-to-Text v2 StreamingRecognize
// session.
//
// IMPORTANT: Google STT v2 does NOT support speaker diarization in streaming
// mode — diarization is available only in BatchRecognize/Recognize (see the
// Chirp-3 docs). This adapter therefore provides realtime TRANSCRIPTION only:
// frames carry Text without speaker labels (no Segment/Speakers). Streaming
// speaker diarization in the Voice Agent comes from Deepgram/AssemblyAI.
func (p *Provider) StartSpeakerStream(ctx context.Context, opts speaker.Options, format speaker.AudioFormat) (speaker.SpeakerStream, error) {
	creds, err := p.resolveGoogleStreamingCredentials()
	if err != nil {
		return nil, err
	}
	projectID, err := p.resolveProjectID(ctx, creds)
	if err != nil {
		return nil, err
	}

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = p.Model
	}
	if model == "" {
		model = "latest_long"
	}
	// Chirp 3 is served only from the regional v2 endpoints, never from the
	// global location. Its streaming mode cannot diarize, which this adapter
	// never requests anyway: a diarization request in opts is ignored and the
	// session stays transcription-only.
	location := "global"
	clientOpts := []option.ClientOption{option.WithAuthCredentials(creds)}
	if isChirp3(model) {
		region, err := p.chirp3Region()
		if err != nil {
			return nil, err
		}
		location = region
		model = ModelChirp3
		clientOpts = append(clientOpts, option.WithEndpoint(chirp3Host(region)+":443"))
	}

	f := format.Normalized()
	decoding, err := googleLinear16Decoding(f.SampleRateHz, f.Channels)
	if err != nil {
		return nil, err
	}

	client, err := speech.NewClient(ctx, clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("google stt v2 client: %w", err)
	}
	stream, err := client.StreamingRecognize(ctx)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("google stt v2 streaming open: %w", err)
	}

	configReq := &speechpb.StreamingRecognizeRequest{
		Recognizer: fmt.Sprintf("projects/%s/locations/%s/recognizers/_", projectID, location),
		StreamingRequest: &speechpb.StreamingRecognizeRequest_StreamingConfig{
			StreamingConfig: &speechpb.StreamingRecognitionConfig{
				Config: &speechpb.RecognitionConfig{
					DecodingConfig: &speechpb.RecognitionConfig_ExplicitDecodingConfig{
						ExplicitDecodingConfig: decoding,
					},
					LanguageCodes: []string{mapLanguageCode(opts.Language)},
					Model:         model,
				},
			},
		},
	}
	if err := stream.Send(configReq); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("google stt v2 send config: %w", err)
	}

	return &googleSpeakerStream{
		client:   client,
		stream:   stream,
		provider: p.Name(),
		model:    model,
		openedAt: time.Now(),
	}, nil
}

// googleStreamClient is the minimal surface of the v2 StreamingRecognize bidi
// stream. Using an interface (rather than the generated stream type) keeps the
// adapter robust against grpc codegen changes and makes the receive loop
// testable with a fake stream.
type googleStreamClient interface {
	Send(*speechpb.StreamingRecognizeRequest) error
	Recv() (*speechpb.StreamingRecognizeResponse, error)
	CloseSend() error
}

type googleSpeakerStream struct {
	client   *speech.Client
	stream   googleStreamClient
	provider string
	model    string
	openedAt time.Time

	mu  sync.Mutex
	seq int64
}

func (s *googleSpeakerStream) SendAudio(_ context.Context, chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	return s.stream.Send(&speechpb.StreamingRecognizeRequest{
		StreamingRequest: &speechpb.StreamingRecognizeRequest_Audio{Audio: append([]byte(nil), chunk...)},
	})
}

func (s *googleSpeakerStream) EndAudio(_ context.Context) error {
	return s.stream.CloseSend()
}

func (s *googleSpeakerStream) Receive(_ context.Context) (*speaker.SpeakerFrame, error) {
	for {
		resp, err := s.stream.Recv()
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.seq++
		seq := s.seq
		s.mu.Unlock()
		latency := time.Since(s.openedAt).Milliseconds()
		if frame := googleStreamingTranscriptFrame(resp, s.provider, s.model, seq, latency); frame != nil {
			return frame, nil
		}
		// Speech-event-only / empty responses carry no transcript; keep reading.
	}
}

func (s *googleSpeakerStream) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

// googleStreamingTranscriptFrame maps a v2 StreamingRecognizeResponse to a
// transcription-only SpeakerFrame. v2 streaming cannot diarize, so frames carry
// Text + IsFinal and no speaker dimensions. Returns nil when the response
// carries no transcript text.
func googleStreamingTranscriptFrame(resp *speechpb.StreamingRecognizeResponse, provider, model string, sequence, latencyMs int64) *speaker.SpeakerFrame {
	if resp == nil {
		return nil
	}
	var text strings.Builder
	final := false
	for _, result := range resp.GetResults() {
		alts := result.GetAlternatives()
		if len(alts) == 0 {
			continue
		}
		t := strings.TrimSpace(alts[0].GetTranscript())
		if t == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteByte(' ')
		}
		text.WriteString(t)
		if result.GetIsFinal() {
			final = true
		}
	}
	out := strings.TrimSpace(text.String())
	if out == "" {
		return nil
	}
	return &speaker.SpeakerFrame{
		Provider:  provider,
		Model:     model,
		Sequence:  sequence,
		Text:      out,
		IsFinal:   final,
		LatencyMs: latencyMs,
	}
}

// googleLinear16Decoding builds the explicit LINEAR16 decoding config for the
// v2 streaming request. Sample rate and channel count arrive as int; the proto
// fields are int32, so a value outside what an audio stream can carry is an
// error rather than a silently wrapped number.
func googleLinear16Decoding(sampleRateHz, channels int) (*speechpb.ExplicitDecodingConfig, error) {
	if sampleRateHz <= 0 || sampleRateHz > maxGoogleSampleRateHz {
		return nil, fmt.Errorf("google stt v2: sample rate %d Hz out of range", sampleRateHz)
	}
	if channels <= 0 || channels > maxGoogleChannels {
		return nil, fmt.Errorf("google stt v2: channel count %d out of range", channels)
	}
	return &speechpb.ExplicitDecodingConfig{
		Encoding:          speechpb.ExplicitDecodingConfig_LINEAR16,
		SampleRateHertz:   int32(sampleRateHz),
		AudioChannelCount: int32(channels),
	}, nil
}

// resolveGoogleStreamingCredentials loads OAuth credentials for v2 streaming:
// an inline service-account JSON (SPEECHKIT_GOOGLE_STT_CREDENTIALS_JSON) if
// present, otherwise Application Default Credentials (GOOGLE_APPLICATION_CREDENTIALS
// file path or explicit SPEECHKIT_GOOGLE_STT_CREDENTIALS=ambient opt-in).
// SPEECHKIT_GOOGLE_STT_API_KEY is batch REST only and
// is never sufficient for v2 streaming.
func (p *Provider) resolveGoogleStreamingCredentials() (*auth.Credentials, error) {
	credentialsJSONEnv := stt.FirstNonEmptyTrimmed(p.STTCredentialsJSONEnv, envGoogleSTTCredentialsJSON)
	applicationCredentialsEnv := stt.FirstNonEmptyTrimmed(p.ApplicationCredentialsEnv, envGoogleApplicationCreds)

	if raw := stt.FirstNonEmptyTrimmed(os.Getenv(credentialsJSONEnv), p.SecretResolver.Resolve(credentialsJSONEnv)); raw != "" {
		// The JSON is operator-controlled (secret manager/env). Its own "type" field
		// names the credential type, and NewCredentialsFromJSON checks the
		// document against that declared type before loading it — the typed
		// replacement for the deprecated DetectOptions.CredentialsJSON.
		credType, err := googleCredentialType(raw)
		if err != nil {
			return nil, fmt.Errorf("google stt v2: parse %s: %w", credentialsJSONEnv, err)
		}
		creds, err := credentials.NewCredentialsFromJSON(credType, []byte(raw), &credentials.DetectOptions{
			Scopes: []string{googleSTTScope},
		})
		if err != nil {
			return nil, fmt.Errorf("google stt v2: parse %s: %w", credentialsJSONEnv, err)
		}
		return creds, nil
	}

	if googleStreamingCredentialsPresent(p.SecretResolver, applicationCredentialsEnv, credentialsJSONEnv) {
		creds, err := credentials.DetectDefault(&credentials.DetectOptions{
			Scopes: []string{googleSTTScope},
		})
		if err != nil {
			return nil, fmt.Errorf("google stt v2: load application default credentials: %w", err)
		}
		return creds, nil
	}

	return nil, fmt.Errorf("google stt v2 streaming transcription requires service-account/ADC credentials via %s, %s or %s=ambient; %s is batch REST only",
		credentialsJSONEnv, applicationCredentialsEnv, envGoogleSTTCredentials, envGoogleSTTAPIKey)
}

// googleCredentialType reads the "type" field a Google credential JSON
// declares about itself (service_account, authorized_user, external_account,
// ...). A document without one is not a credential configuration this
// provider can load.
func googleCredentialType(raw string) (credentials.CredType, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(raw), &head); err != nil {
		return "", fmt.Errorf("credential JSON: %w", err)
	}
	if strings.TrimSpace(head.Type) == "" {
		return "", errors.New("credential JSON has no \"type\" field")
	}
	return credentials.CredType(head.Type), nil
}

func googleStreamingCredentialsPresent(resolver stt.SecretResolver, applicationCredentialsEnv, credentialsJSONEnv string) bool {
	if strings.TrimSpace(os.Getenv(envGoogleSTTCredentials)) == "ambient" {
		return true
	}
	applicationCredentialsEnv = stt.FirstNonEmptyTrimmed(applicationCredentialsEnv, envGoogleApplicationCreds)
	credentialsJSONEnv = stt.FirstNonEmptyTrimmed(credentialsJSONEnv, envGoogleSTTCredentialsJSON)
	if value, ok := os.LookupEnv(applicationCredentialsEnv); ok {
		return strings.TrimSpace(value) != ""
	}
	if value, ok := os.LookupEnv(credentialsJSONEnv); ok {
		return strings.TrimSpace(value) != ""
	}
	if strings.TrimSpace(resolver.Resolve(applicationCredentialsEnv)) != "" {
		return true
	}
	return strings.TrimSpace(resolver.Resolve(credentialsJSONEnv)) != ""
}

// Credential env names a host can present to a user when streaming
// transcription is unavailable for lack of credentials.
const (
	EnvAPIKey                 = envGoogleSTTAPIKey
	EnvCloudAPIKey            = envGoogleCloudSTTAPIKey
	EnvLegacyAPIKey           = envGoogleLegacySTTAPIKey
	EnvCredentialsJSON        = envGoogleSTTCredentialsJSON
	EnvCredentials            = envGoogleSTTCredentials
	EnvApplicationCredentials = envGoogleApplicationCreds
)

// StreamingCredentialsPresent reports whether service-account or ADC
// credentials are configured for streaming recognition under the default env
// names, or ambient ADC is explicitly enabled in the process environment.
// Batch transcription only needs an API key and is unaffected.
// Use (*Provider).StreamingCredentialsPresent to honour a per-instance
// resolver and custom env names.
func StreamingCredentialsPresent() bool {
	return googleStreamingCredentialsPresent(nil, "", "")
}

// StreamingCredentialsPresent reports whether this provider can open a
// streaming session: it checks the provider's configured env names through
// its SecretResolver.
func (p *Provider) StreamingCredentialsPresent() bool {
	return googleStreamingCredentialsPresent(p.SecretResolver, p.ApplicationCredentialsEnv, p.STTCredentialsJSONEnv)
}
