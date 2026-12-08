package discovery

import (
	"net"
	"net/url"
	"unicode"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"strconv"
	"strings"

	"github.com/hashicorp/mdns"
)

// Record is one SpeechKit server found on the LAN. URL is the only dial
// address; credentials never belong here.
type Record struct {
	InstanceName string   `json:"instanceName"`
	URL          string   `json:"url"`
	Modes        []string `json:"modes,omitempty"`
	Version      string   `json:"version,omitempty"`
	// ID is the server's stable, non-secret instance id (dev_…), when the
	// announcement carried a well-formed one.
	ID string `json:"id,omitempty"`
}

var credentialTXTKeys = map[string]struct{}{
	"token":    {},
	"auth":     {},
	"password": {},
	"secret":   {},
	"bearer":   {},
}

// ParseTXT reads `key=value` TXT lines as the announcer emits them.
// Missing url is not a dialable server. An announcement that carried
// credential keys is rejected whole — pairing tokens travel out of band.
func ParseTXT(instanceName string, lines []string) (Record, bool) {
	attrs := make(map[string]string, len(lines))
	for _, line := range lines {
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if _, drop := credentialTXTKeys[strings.ToLower(key)]; drop {
			return Record{}, false
		}
		attrs[key] = line[eq+1:]
	}
	serverURL := attrs["url"]
	if !validDiscoveryURL(serverURL) {
		return Record{}, false
	}
	var modes []string
	for _, part := range strings.Split(attrs["modes"], ",") {
		if m := strings.TrimSpace(part); m != "" {
			modes = append(modes, m)
		}
	}
	id := strings.TrimSpace(attrs["id"])
	if !ValidInstanceID(id) {
		id = ""
	}
	return Record{
		InstanceName: instanceName,
		URL:          serverURL,
		Modes:        modes,
		Version:      strings.TrimSpace(attrs["version"]),
		ID:           id,
	}, true
}

func recordFromEntry(e *mdns.ServiceEntry) (Record, bool) {
	if e == nil {
		return Record{}, false
	}
	name := instanceName(e.Name)
	if rec, ok := ParseTXT(name, e.InfoFields); ok {
		return rec, true
	}
	// A malformed advertisement must not bypass TXT validation via the
	// address fallback. Only entries without a URL may use it.
	for _, line := range e.InfoFields {
		key, _, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "url") {
			return Record{}, false
		}
	}
	host := ""
	if e.AddrV4 != nil && !e.AddrV4.IsUnspecified() {
		host = e.AddrV4.String()
	} else if e.AddrV6 != nil && !e.AddrV6.IsUnspecified() {
		host = e.AddrV6.String()
	}
	if host == "" || e.Port <= 0 {
		return Record{}, false
	}
	lines := append([]string(nil), e.InfoFields...)
	lines = append(lines, "url=http://"+net.JoinHostPort(host, strconv.Itoa(e.Port)))
	return ParseTXT(name, lines)
}

func instanceName(fqdn string) string {
	name := strings.TrimSuffix(fqdn, ".")
	name = strings.TrimSuffix(name, "."+ServiceType+".local")
	if i := strings.IndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	if name == "" {
		return fqdn
	}
	return name
}

// Discovery is a LAN source, so HTTP and private hosts are intentional.
// Dial-time scope enforcement remains the client's responsibility.
func validDiscoveryURL(raw string) bool {
	if raw != strings.TrimSpace(raw) || strings.Contains(raw, "#") {
		return false
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil || strings.ContainsFunc(decoded, unicode.IsControl) {
		return false
	}
	if err := netsec.ValidateProviderURL(raw, netsec.ValidationOptions{AllowHTTP: true, AllowLoopback: true, AllowPrivate: true}); err != nil {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsUnspecified() && !ip.IsMulticast()
	}
	if strings.HasPrefix(u.Host, "[") || (strings.Contains(u.Host, ":") && u.Port() == "") {
		return false
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !isDNSLabelChar(c) {
				return false
			}
		}
	}
	return true
}

func isDNSLabelChar(c rune) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-'
}
