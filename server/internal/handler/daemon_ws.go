package handler

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func (h *Handler) DaemonWebSocket(w http.ResponseWriter, r *http.Request) {
	if h.DaemonHub == nil {
		writeErrorCode(w, http.StatusInternalServerError, "daemon_websocket_misconfigured", "daemon websocket unavailable")
		return
	}

	runtimeIDs := parseRuntimeIDs(r)
	userID := requestUserID(r)
	if len(runtimeIDs) == 0 && userID == "" {
		writeError(w, http.StatusBadRequest, "runtime_ids or user identity required")
		return
	}

	identity, ok := h.buildDaemonWebSocketIdentity(w, r, runtimeIDs, userID)
	if !ok {
		return
	}
	h.DaemonHub.HandleWebSocket(w, r, identity)
}

// buildDaemonWebSocketIdentity authenticates the connection's entire runtime
// set with one narrow query and seeds the connection-scoped heartbeat leases.
// The heartbeat hot path uses the authenticated connection's fixed scope
// without re-reading agent_runtime every 15 seconds.
func (h *Handler) buildDaemonWebSocketIdentity(w http.ResponseWriter, r *http.Request, runtimeIDs []string, userID string) (daemonws.ClientIdentity, bool) {
	identity := daemonws.ClientIdentity{
		AuthPath:           middleware.DaemonAuthPathFromContext(r.Context()),
		DaemonID:           middleware.DaemonIDFromContext(r.Context()),
		DaemonTokenHash:    daemonTokenHashForRequest(r),
		DaemonTokenOwnerID: middleware.DaemonTokenOwnerIDFromContext(r.Context()),
		UserID:             userID,
		RuntimeIDs:         runtimeIDs,
		RuntimeLeases:      make(map[string]*daemonws.RuntimeLease, len(runtimeIDs)),
		ClientVersion:      r.Header.Get("X-Client-Version"),
		Capabilities:       r.Header.Get("X-Client-Capabilities"),
	}
	if pat, ok := middleware.PersonalAccessTokenFromContext(r.Context()); ok {
		identity.PersonalAccessToken = &daemonws.PersonalAccessToken{
			TokenPrefix: pat.TokenPrefix,
			Scopes:      pat.Scopes,
			WorkspaceID: pat.WorkspaceID,
		}
	}
	if len(runtimeIDs) == 0 {
		return identity, true
	}

	runtimeUUIDs, ok := parseUUIDSliceOrBadRequest(w, runtimeIDs, "runtime_ids")
	if !ok {
		return daemonws.ClientIdentity{}, false
	}
	rows, err := h.Queries.GetAgentRuntimeHeartbeatLeases(r.Context(), runtimeUUIDs)
	if err != nil {
		slog.Warn("load daemon websocket runtime leases failed", "runtimes", len(runtimeIDs), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load runtimes")
		return daemonws.ClientIdentity{}, false
	}
	byID := make(map[string]int, len(rows))
	for index, row := range rows {
		byID[uuidToString(row.ID)] = index
	}

	workspaceIDs := make([]string, 0, len(runtimeIDs))
	seenWorkspaceIDs := make(map[string]struct{}, len(runtimeIDs))
	// Account credentials identify the registration principal. A provider row
	// is not machine proof: bind only a server-enrolled machine owned by that
	// principal, with a complete unambiguous authorized runtime set.
	accountDaemonID := ""
	canBindAccount := identity.DaemonID == "" && userID != ""
	for runtimeIndex, runtimeID := range runtimeIDs {
		index, found := byID[uuidToString(runtimeUUIDs[runtimeIndex])]
		if !found {
			writeError(w, http.StatusNotFound, "runtime not found")
			return daemonws.ClientIdentity{}, false
		}
		rt := rows[index]
		// Daemon-token connections prove the scoped machine identity: the
		// token's daemon_id must cover every runtime. An owner-bound token
		// additionally must not act on a runtime owned by someone else
		// (MUL-8154); an ownerless legacy token stays machine-scoped only.
		if identity.DaemonID != "" {
			if !rt.DaemonID.Valid || strings.TrimSpace(rt.DaemonID.String) == "" || rt.DaemonID.String != identity.DaemonID {
				writeError(w, http.StatusNotFound, "runtime not found")
				return daemonws.ClientIdentity{}, false
			}
			if tokenOwner := middleware.DaemonTokenOwnerIDFromContext(r.Context()); tokenOwner != "" &&
				rt.OwnerID.Valid && uuidToString(rt.OwnerID) != tokenOwner {
				writeError(w, http.StatusNotFound, "runtime not found")
				return daemonws.ClientIdentity{}, false
			}
		}
		workspaceID := uuidToString(rt.WorkspaceID)
		if !h.requireDaemonWorkspaceAccess(w, r, workspaceID) {
			return daemonws.ClientIdentity{}, false
		}
		if identity.DaemonID == "" {
			// Account credential. The runtime owner or any member of an
			// enrolled machine may connect; an unenrolled runtime owned by
			// someone else is not reachable (MUL-8154 ownership rules).
			ownedByUser := rt.OwnerID.Valid && uuidToString(rt.OwnerID) == userID
			if !ownedByUser && userID != "" &&
				(!rt.DaemonID.Valid || strings.TrimSpace(rt.DaemonID.String) == "" ||
					h.daemonIdentityExists(workspaceID, rt.DaemonID.String) == 0) {
				writeError(w, http.StatusNotFound, "runtime not found")
				return daemonws.ClientIdentity{}, false
			}
		}
		// Account credentials identify the registration principal. A provider row
		// is not machine proof: bind only a server-enrolled machine owned by that
		// principal, with a complete unambiguous authorized runtime set.
		if canBindAccount {
			if !rt.EnrolledOwnerID.Valid || uuidToString(rt.EnrolledOwnerID) != userID || !rt.OwnerID.Valid || uuidToString(rt.OwnerID) != userID || !rt.DaemonID.Valid || strings.TrimSpace(rt.DaemonID.String) == "" {
				canBindAccount = false
			} else if accountDaemonID == "" {
				accountDaemonID = rt.DaemonID.String
			} else if accountDaemonID != rt.DaemonID.String {
				canBindAccount = false
			}
		}
		if workspaceID != "" {
			if _, ok := seenWorkspaceIDs[workspaceID]; !ok {
				seenWorkspaceIDs[workspaceID] = struct{}{}
				workspaceIDs = append(workspaceIDs, workspaceID)
			}
		}
		identity.RuntimeLeases[runtimeID] = daemonws.NewRuntimeLease(
			workspaceID,
			rt.Status,
			rt.LastSeenAt.Time,
			rt.LastSeenAt.Valid,
		)
		identity.RuntimeLeases[runtimeID].MachineKey = restartMachineKey(workspaceID, uuidToString(rt.OwnerID), rt.DaemonID.String)
	}

	primaryWorkspaceID := ""
	if len(workspaceIDs) > 0 {
		primaryWorkspaceID = workspaceIDs[0]
	}
	identity.WorkspaceID = primaryWorkspaceID
	identity.WorkspaceIDs = workspaceIDs
	if canBindAccount {
		identity.DaemonID = accountDaemonID
	}
	return identity, true
}

// daemonTokenHashForRequest returns the hash of the mdt_ token behind a
// daemon-token request: the one DaemonAuth recorded, or — for a request that
// carries a daemon context without passing DaemonAuth — the Authorization
// header's. Empty for user credentials.
func daemonTokenHashForRequest(r *http.Request) string {
	if middleware.DaemonWorkspaceIDFromContext(r.Context()) == "" {
		return ""
	}
	if hash := middleware.DaemonTokenHashFromContext(r.Context()); hash != "" {
		return hash
	}
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(raw, "mdt_") {
		return ""
	}
	return auth.HashToken(raw)
}

func parseRuntimeIDs(r *http.Request) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	for _, raw := range r.URL.Query()["runtime_id"] {
		add(raw)
	}
	for _, raw := range r.URL.Query()["runtime_ids"] {
		add(raw)
	}
	return out
}

// daemonIdentityExists reports whether the machine namespace has a
// registration identity row (ownerless reservations count).
func (h *Handler) daemonIdentityExists(workspaceID, daemonID string) int {
	n, err := h.Queries.CountDaemonRegistrationIdentity(context.Background(),
		db.CountDaemonRegistrationIdentityParams{WorkspaceID: parseUUID(workspaceID), DaemonID: daemonID})
	if err != nil {
		return 0
	}
	return int(n)
}
