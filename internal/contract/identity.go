package contract

// Environment variables that Pane sets.
const (
	EnvOrchestrationSessionID = "PANE_ORCHESTRATION_SESSION_ID"
	EnvPaneID                 = "PANE_SESSION_ID"
)

const (
	scopeSession = "session:"
	scopePane    = "pane:"
)

// Scope is "session:<id>" for a lead Session or "pane:<id>" for a worker.
type Scope string

// Identity owns runs. Every read and change compares the whole value.
//
// The hub sets ClientID from the credential it verified, never from a value the
// client sent. Scope is claimed by the client and separates Sessions that share
// one credential; it is not a security boundary between them.
type Identity struct {
	ClientID string
	Scope    Scope
}

// ScopeFromEnv derives the caller's scope. lookup has the shape of os.LookupEnv.
// Empty variables count as unset. A set but malformed variable is an error
// rather than a fallback, so a run never lands under the wrong owner.
func ScopeFromEnv(lookup func(string) (string, bool)) (Scope, error) {
	for _, v := range []struct{ env, prefix string }{
		{EnvOrchestrationSessionID, scopeSession},
		{EnvPaneID, scopePane},
	} {
		id, ok := lookup(v.env)
		if !ok || id == "" {
			continue
		}
		s := Scope(v.prefix + id)
		if err := s.Validate(); err != nil {
			return "", NewError(CodeUnauthorized, v.env+" is malformed")
		}
		return s, nil
	}
	return "", NewError(CodeUnauthorized, "not inside Pane: "+EnvOrchestrationSessionID+" and "+EnvPaneID+" are unset")
}
