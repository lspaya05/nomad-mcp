package contract

// RouteJoin redeems an invite. It takes no credential: knowing the invite's
// lookup value is the proof, and the answer is sealed under the code itself.
const RouteJoin = "POST /v1/join" // JoinRequest -> JoinResponse

// JoinPath is the request path of RouteJoin.
func JoinPath() string { return "/v1/join" }

// JoinRequest names an invite by a value derived from its code.
type JoinRequest struct {
	ID string `json:"id"` // 64 lowercase hex digits
	// Host is the joining machine's tailnet name, so that the hub knows which
	// worker certificate replaces which.
	Host string `json:"host,omitempty"`
}

// JoinResponse carries what the inviter sealed for the joining machine.
type JoinResponse struct {
	Sealed []byte `json:"sealed"`
}

const (
	// CodeInviteInvalid covers a wrong, spent and expired code alike.
	CodeInviteInvalid Code = "INVITE_INVALID"
	CodeRateLimited   Code = "RATE_LIMITED"
)

func init() {
	httpStatus[CodeInviteInvalid] = 404
	httpStatus[CodeRateLimited] = 429
}
