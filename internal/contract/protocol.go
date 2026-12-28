package contract

import (
	"regexp"
	"strconv"
)

// The bridge and the hub each speak a protocol version. The hub accepts its own
// and the one before, so it can be upgraded ahead of the bridges. A client that
// sends none is version 1. Runner routes are not versioned.
const (
	Protocol       = 2
	MinProtocol    = Protocol - 1
	HeaderProtocol = "Pane-Cluster-Protocol"
	// HeaderVersion is the version installed on the host, sent on RoutePin.
	HeaderVersion = "Pane-Cluster-Version"
)

// CodeProtocol means the hub does not speak the client's protocol version.
const CodeProtocol Code = "PROTOCOL_UNSUPPORTED"

func init() { httpStatus[CodeProtocol] = 426 }

// ParseProtocol reads HeaderProtocol and rejects a version this hub does not
// speak.
func ParseProtocol(header string) (int, error) {
	v := 1
	if header != "" {
		n, err := strconv.Atoi(header)
		if err != nil {
			return 0, NewError(CodeInvalidArgument, HeaderProtocol+" must be a number")
		}
		v = n
	}
	if v < MinProtocol || v > Protocol {
		upgrade := "update this host"
		if v > Protocol {
			upgrade = "upgrade the hub first"
		}
		return 0, NewError(CodeProtocol, "the hub speaks protocol "+strconv.Itoa(MinProtocol)+" to "+
			strconv.Itoa(Protocol)+", this client "+strconv.Itoa(v)+": "+upgrade)
	}
	return v, nil
}

// RoutePin answers a client with the version it is approved to run.
const RoutePin = "GET /v1/client/pin" // -> PinResponse

// PinPath is the request path of RoutePin.
func PinPath() string { return "/v1/client/pin" }

// PinResponse names the release a client should run. Version and ManifestDigest
// are empty while nothing is pinned.
type PinResponse struct {
	Version string `json:"version,omitempty"`
	// ManifestDigest is the SHA-256 of the release's manifest.json.
	ManifestDigest string `json:"manifest_digest,omitempty"`
	// Protocol and MinProtocol are what the hub speaks.
	Protocol    int `json:"protocol"`
	MinProtocol int `json:"min_protocol"`
	// CertDays is as in RunResponse.
	CertDays *int `json:"cert_days,omitempty"`
}

var releaseVersion = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

// ValidateVersion accepts a release version such as v1.2.3. A valid version is
// also safe as a file name.
func ValidateVersion(v string) error {
	if !releaseVersion.MatchString(v) {
		return NewError(CodeInvalidArgument, "a version looks like v1.2.3")
	}
	return nil
}

// CompareVersions orders two release versions, returning -1, 0 or 1.
func CompareVersions(a, b string) int {
	x, y := releaseVersion.FindStringSubmatch(a), releaseVersion.FindStringSubmatch(b)
	for i := 1; i < 4 && x != nil && y != nil; i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			if m < n {
				return -1
			}
			return 1
		}
	}
	return 0
}
