//go:build linux

package voiceagent

import "strings"

// normalizeThinkMode validates a start frame's think_mode for the resolved provider. "platform" moves reasoning
// to the owner's platform mode and exists only where the vendor can call a custom LLM (Deepgram, AssemblyAI); the
// speech-to-speech providers reason inside their own model and reject it, as does a session with turn receipts.
// A non-empty code is the fatal error to send.
func normalizeThinkMode(value, provider string, turnReceipts bool) (mode, code, message string) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return "", "", ""
	case "managed":
		return "managed", "", ""
	case "platform":
		switch {
		case provider != "deepgram" && provider != "assemblyai":
			return "", "unsupported_think_mode", "Platform think mode requires Deepgram or AssemblyAI native Voice."
		case turnReceipts:
			return "", "unsupported_think_mode", "Platform think mode does not support turn receipts."
		}
		return "platform", "", ""
	default:
		return "", "invalid_think_mode", "think_mode must be \"managed\" or \"platform\"."
	}
}
