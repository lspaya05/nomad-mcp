package hub

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

// NewServer returns an HTTP server for the hub with its timeouts. The read and
// write timeouts leave room for a snapshot upload on a slow link, which is far
// longer than the longest status wait.
func NewServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      6 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
}

// Handler serves every route of the contract.
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	for route, f := range map[string]func(http.ResponseWriter, *http.Request) (any, error){
		contract.RouteSubmit:          h.scoped(h.submit),
		contract.RouteStatus:          h.scoped(h.status),
		contract.RouteResult:          h.scoped(h.result),
		contract.RouteCancel:          h.scoped(h.cancel),
		contract.RouteSpawnOffer:      h.scoped(h.spawnOffer),
		contract.RouteSubmitSpawn:     h.scoped(h.submitSpawn),
		contract.RouteClaim:           h.scoped(h.claimSpawn),
		contract.RouteUpdate:          h.scoped(h.updateSpawn),
		contract.RouteUploadSnapshot:  h.client(h.uploadSnapshot),
		contract.RoutePin:             h.client(h.clientPin),
		contract.RouteRunnerSnapshot:  h.runnerSnapshot,
		contract.RouteRunnerArtifact:  h.runnerArtifact,
		contract.RouteRunnerResult:    h.runnerResult,
		contract.RouteJoin:            h.join,
		contract.RouteWorkerInstalled: h.client(h.workerInstalled),
	} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			body, err := f(w, r)
			switch {
			case err != nil:
				h.writeError(w, r, err)
			case body == nil:
				w.WriteHeader(http.StatusNoContent)
			default:
				if b, ok := body.(fileBody); ok {
					defer b.file.Close()
					w.Header().Set(contract.HeaderContentType, contract.ContentTypeSnapshot)
					http.ServeContent(w, r, "", time.Time{}, b.file)
					return
				}
				writeJSON(w, http.StatusOK, body)
			}
		})
	}
	return mux
}

type fileBody struct{ file *os.File }

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set(contract.HeaderContentType, contract.ContentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // the client has gone if this fails
}

func (h *Hub) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var e *contract.Error
	if !errors.As(err, &e) {
		h.log.Error("request failed", "route", r.Pattern, "err", err)
		e = contract.NewError(contract.CodeInternal, "internal error")
	}
	writeJSON(w, e.Code.HTTPStatus(), contract.ErrorResponse{Error: *e})
}

func bearer(r *http.Request) (string, error) {
	token, ok := strings.CutPrefix(r.Header.Get(contract.HeaderAuthorization), contract.BearerPrefix)
	if !ok || token == "" {
		return "", errUnauthorized
	}
	return token, nil
}

// client authenticates a client route.
func (h *Hub) client(f func(http.ResponseWriter, *http.Request, string) (any, error)) func(http.ResponseWriter, *http.Request) (any, error) {
	return func(w http.ResponseWriter, r *http.Request) (any, error) {
		token, err := bearer(r)
		if err != nil {
			return nil, err
		}
		id, err := h.store.authenticate(r.Context(), token)
		if err != nil {
			return nil, err
		}
		protocol, err := contract.ParseProtocol(r.Header.Get(contract.HeaderProtocol))
		if err != nil {
			return nil, err
		}
		// Only for the report on stale hosts, so a failure does not fail the call.
		if err := h.store.seen(r.Context(), id, protocol, h.clock.Now()); err != nil {
			h.log.Warn("call not recorded", "client", id, "err", err)
		}
		return f(w, r, id)
	}
}

// scoped authenticates a client route that acts on runs.
func (h *Hub) scoped(f func(*http.Request, contract.Identity) (any, error)) func(http.ResponseWriter, *http.Request) (any, error) {
	return h.client(func(w http.ResponseWriter, r *http.Request, clientID string) (any, error) {
		who := contract.Identity{ClientID: clientID, Scope: contract.Scope(r.Header.Get(contract.HeaderScope))}
		if err := who.Validate(); err != nil {
			return nil, err
		}
		r.Body = http.MaxBytesReader(w, r.Body, contract.MaxJSONBytes)
		return f(r, who)
	})
}

func readJSON(body io.Reader, v any) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return contract.NewError(contract.CodeInvalidArgument, "request body is incomplete or too large")
	}
	if err := json.Unmarshal(data, v); err != nil {
		return contract.NewError(contract.CodeInvalidArgument, "request body is not valid JSON")
	}
	return nil
}

func (h *Hub) submit(r *http.Request, who contract.Identity) (any, error) {
	var req contract.SubmitRequest
	if err := readJSON(r.Body, &req); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ctx := context.WithoutCancel(r.Context())
	row, existing, err := h.insert(ctx, who, req)
	if err != nil {
		return nil, err
	}
	if !existing {
		if h.crash("submitted") {
			return nil, errCrash
		}
		// The run is recorded; whatever fails here, the Run loop retries.
		if err := h.advance(ctx, row.ID); err != nil {
			h.log.Warn("run not dispatched yet", "run", row.ID, "err", err)
		}
		if row, err = h.store.run(ctx, row.ID); err != nil {
			return nil, err
		}
	}
	return contract.RunResponse{RunID: row.ID, State: row.State, Existing: existing, CertDays: h.certDays(ctx)}, nil
}

// insert records a pending run, or returns the run that already has this request
// ID. One transaction, so simultaneous duplicates make one run.
func (h *Hub) insert(ctx context.Context, who contract.Identity, req contract.SubmitRequest) (row run, existing bool, err error) {
	err = h.store.tx(ctx, func(tx *sql.Tx) error {
		old, err := queryRun(ctx, tx, "client_id = ? AND scope = ? AND request_id = ?", who.ClientID, string(who.Scope), req.RequestID)
		switch {
		case err == nil:
			if old.InputHash != req.InputHash() {
				// The run is the caller's own, so naming it lets an agent that lost
				// the first answer recover.
				return contract.NewError(contract.CodeRequestConflict, "request_id was used by run "+old.ID+" with different inputs")
			}
			row, existing = old, true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if !slices.Contains(h.policy.Templates, req.Template) {
			return contract.NewError(contract.CodePolicyDenied, "template is not allowed")
		}
		if err := h.allowProfile(req.Profile); err != nil {
			return err
		}
		// The client may have been revoked after it authenticated.
		var revoked bool
		if err := tx.QueryRowContext(ctx, "SELECT revoked FROM clients WHERE name = ?", who.ClientID).Scan(&revoked); err != nil {
			return err
		}
		if revoked {
			return errUnauthorized
		}
		now := h.clock.Now().UnixMilli()
		// This also restarts the snapshot's retention.
		err = oneRow(tx.ExecContext(ctx, "UPDATE snapshots SET uploaded_at = ? WHERE client_id = ? AND digest = ?",
			now, who.ClientID, req.SnapshotDigest))
		if errors.Is(err, errStale) {
			return contract.NewError(contract.CodeSnapshotMissing, "upload the snapshot first")
		}
		if err != nil {
			return err
		}
		var pending, mine, mineActive int
		if err := tx.QueryRowContext(ctx, `SELECT
				COUNT(*) FILTER (WHERE state = ?1),
				COUNT(*) FILTER (WHERE state = ?1 AND client_id = ?2 AND template <> ?7),
				COUNT(*) FILTER (WHERE state IN (?3, ?4, ?5, ?6) AND client_id = ?2 AND template <> ?7)
			FROM runs`, contract.StatePending, who.ClientID,
			contract.StateDispatching, contract.StateQueued, contract.StateRunning, contract.StateCanceling, contract.ReserveTemplate,
		).Scan(&pending, &mine, &mineActive); err != nil {
			return err
		}
		row = run{State: contract.StatePending, CreatedAt: now}
		if mine+mineActive >= h.policy.MaxConcurrentPerClient {
			if pending >= h.policy.MaxQueued {
				return contract.NewError(contract.CodePolicyDenied, "too many runs are waiting; try again later")
			}
			row.Reason = "waiting for a free slot"
		}
		var random [16]byte
		rand.Read(random[:])
		row.ID = contract.NewRunID(random)
		_, err = tx.ExecContext(ctx, `INSERT INTO runs
			(id, client_id, scope, request_id, input_hash, template, profile, digest, state, reason, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.ID, who.ClientID, string(who.Scope), req.RequestID, req.InputHash(), req.Template, req.Profile,
			req.SnapshotDigest, row.State, row.Reason, now)
		return err
	})
	return row, existing, err
}

func (h *Hub) status(r *http.Request, who contract.Identity) (any, error) {
	req := contract.StatusRequest{RunID: r.PathValue(contract.ParamRunID)}
	if q := r.URL.Query(); q.Has(contract.QueryWaitMS) {
		n, err := strconv.Atoi(q.Get(contract.QueryWaitMS))
		if err != nil {
			return nil, contract.NewError(contract.CodeInvalidArgument, "wait_ms must be a number")
		}
		req.WaitMS = n
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	row, err := h.store.ownedRun(r.Context(), who, req.RunID)
	if err != nil {
		return nil, err
	}
	if seen := row.State; req.WaitMS > 0 && !seen.Terminal() {
		timeout := h.clock.After(time.Duration(req.WaitMS) * time.Millisecond)
		for waiting := true; waiting; {
			// Watch before reading, so no change falls between the two.
			changed := h.watch()
			if row, err = h.store.ownedRun(r.Context(), who, req.RunID); err != nil {
				return nil, err
			}
			if row.State != seen {
				break
			}
			select {
			case <-changed:
			case <-timeout:
				waiting = false
			case <-r.Context().Done():
				waiting = false
			}
		}
	}
	end := h.clock.Now().UnixMilli()
	if row.State.Terminal() {
		end = row.FinishedAt
	}
	resp := contract.StatusResponse{RunID: row.ID, State: row.State, Reason: row.Reason, ElapsedMS: end - row.CreatedAt}
	if isSpawn(&row) {
		if err := h.spawnStatus(r.Context(), row, &resp); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func (h *Hub) result(r *http.Request, who contract.Identity) (any, error) {
	req := contract.ResultRequest{RunID: r.PathValue(contract.ParamRunID), Cursor: r.URL.Query().Get(contract.QueryCursor)}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	row, err := h.store.ownedRun(r.Context(), who, req.RunID)
	if err != nil {
		return nil, err
	}
	resp := contract.ResultResponse{RunID: row.ID, State: row.State}
	if isSpawn(&row) {
		var status contract.StatusResponse
		status.Reason = row.Reason
		if err := h.spawnStatus(r.Context(), row, &status); err != nil {
			return nil, err
		}
		resp.Reason, resp.Spawn = status.Reason, status.Spawn
		return resp, nil
	}
	if !row.State.Terminal() {
		return resp, nil
	}
	resp.Reason, resp.Counts, resp.FailedTest = row.Reason, row.Counts, row.FailedTest
	resp.LogSize, resp.JUnitSize = row.LogSize, row.JUnitSize

	c := contract.Cursor{Source: contract.SourceFailure}
	if req.Cursor != "" {
		if c, err = contract.ParseCursor(req.Cursor); err != nil {
			return nil, err
		}
	} else if row.FailureMessage == "" {
		return resp, nil
	}
	var chunk []byte
	var size int
	switch c.Source {
	case contract.SourceFailure:
		size = len(row.FailureMessage)
		start := min(c.Offset, size)
		chunk = []byte(row.FailureMessage[start:min(start+contract.MaxPageBytes, size)])
	case contract.SourceLog:
		chunk, size, err = readAt(h.store.artifactPath(row.ID, contract.ArtifactLog), c.Offset, contract.MaxPageBytes)
	case contract.SourceJUnit:
		chunk, size, err = readAt(h.store.artifactPath(row.ID, contract.ArtifactJUnit), c.Offset, contract.MaxPageBytes)
	}
	if err != nil {
		return nil, err
	}
	page := contract.NewPage(c, size, chunk)
	resp.Page = &page
	return resp, nil
}

func (h *Hub) cancel(r *http.Request, who contract.Identity) (any, error) {
	req := contract.CancelRequest{RunID: r.PathValue(contract.ParamRunID)}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	ctx := context.WithoutCancel(r.Context())
	defer h.lock(req.RunID)()
	row, err := h.store.ownedRun(ctx, who, req.RunID)
	if err != nil {
		return nil, err
	}
	if !row.State.Terminal() {
		if row.State != contract.StateCanceling {
			row.Reason = ""
			if err := h.move(ctx, &row, contract.StateCanceling); err != nil {
				return nil, err
			}
		}
		// The cancel is recorded; the Run loop retries whatever fails here.
		if err := h.step(ctx, &row); err != nil {
			h.log.Warn("run not stopped yet", "run", row.ID, "err", err)
		}
		if row, err = h.store.run(ctx, row.ID); err != nil {
			return nil, err
		}
	}
	return contract.CancelResponse{RunID: row.ID, State: row.State}, nil
}

func (h *Hub) uploadSnapshot(w http.ResponseWriter, r *http.Request, clientID string) (any, error) {
	digest := r.PathValue(contract.ParamDigest)
	if err := contract.ValidateDigest(digest); err != nil {
		return nil, err
	}
	u, err := h.store.receive(w, r, contract.MaxSnapshotBytes, contract.CodeSnapshotTooLarge)
	if err != nil {
		return nil, err
	}
	defer u.discard()
	if u.digest != digest {
		return nil, contract.NewError(contract.CodeSnapshotMismatch, "snapshot does not match its digest")
	}
	// Shutdown cancels the request context; a received upload is still recorded.
	return nil, h.keepSnapshot(context.WithoutCancel(r.Context()), clientID, u)
}
