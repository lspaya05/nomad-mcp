package contract

// RouteJoin redeems an invite. It takes no credential: knowing the invite's
// lookup value is the proof, and the answer is sealed under the code itself.
const RouteJoin = "POST /v1/join" // JoinRequest -> JoinResponse

// JoinPath is the request path of RouteJoin.
func JoinPath() string { return "/v1/join" }

// JoinRequest names an invite by a value derived from its code.
type JoinRequest struct {
	ID string `json:"id"` // 64 lowercase hex digits
}

// RouteWorkerInstalled says that the calling worker runs with its certificate,
// which replaces the ones its host had, or, with no host, that it does not use
// its certificate at all.
const RouteWorkerInstalled = "POST /v1/join/installed" // WorkerInstalledRequest -> no content

// WorkerInstalledPath is the request path of RouteWorkerInstalled.
func WorkerInstalledPath() string { return "/v1/join/installed" }

// WorkerInstalledRequest names the worker's machine.
type WorkerInstalledRequest struct {
	Host string `json:"host"` // its tailnet name; empty if it runs no worker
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
