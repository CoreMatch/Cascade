package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"cascade/internal/backend"
	"cascade/internal/config"
)

// ProxyOption extends the management router with a surface that is not part of
// the core lobby/plugin plumbing.
type ProxyOption func(*proxyOptions)

type proxyOptions struct {
	transfer          TransferService
	transferTokens    []config.TransferTokenConfig
	competition       CompetitionService
	competitionTokens []config.CompetitionTokenConfig
	arenaLobby        arenaLobbyOptions
	arenaBinding      arenaBindingDecisionOptions
}

// WithCompetition mounts the /api/competition control plane. An empty token
// table is meaningful, not absent: the routes then deny every caller with 401.
func WithCompetition(service CompetitionService, tokens []config.CompetitionTokenConfig) ProxyOption {
	return func(options *proxyOptions) {
		options.competition = service
		options.competitionTokens = tokens
	}
}

// CompetitionService is the competition control-plane surface consumed by the
// HTTP layer. Every method hands back a body the proxy has already projected
// for this contract, so no game address, control URL or player join credential
// can reach a competition caller through a path the facade does not own.
type CompetitionService interface {
	ReserveCompetitionRoom(ctx context.Context, principal, requestID string, spec backend.CompetitionSpec) ([]byte, int, error)
	GetCompetitionRoom(ctx context.Context, principal, reservationID string) ([]byte, int, error)
	DeleteCompetitionRoom(ctx context.Context, principal, reservationID string) ([]byte, int, error)
	SubmitCompetitionOperation(ctx context.Context, principal, reservationID string, body json.RawMessage) ([]byte, int, error)
	GetCompetitionOperation(ctx context.Context, principal, reservationID, operationID string) ([]byte, int, error)
	RenewCompetitionRoom(ctx context.Context, principal, reservationID string, body any) ([]byte, int, error)
}

// The three scopes are separate authorities on purpose: an operator can let a
// tournament service open rooms without letting it drive them, and renewal is
// the rarest right of all (it keeps a service-presence lease alive).
const (
	competitionScopeCreate  = "create"
	competitionScopeControl = "control"
	competitionScopeRenew   = "renew"

	competitionCallerKey = "competitionCaller"
	competitionBodyLimit = 1 << 20
)

type competitionCaller struct {
	principal string
	scopes    map[string]struct{}
}

type competitionGrant struct {
	token  string
	caller competitionCaller
}

// competitionFailure is a facade-shaped control-plane rejection: the status and
// registered code a caller sees instead of the manager's internal wording.
type competitionFailure struct {
	status  int
	code    string
	message string
}

// newCompetitionGrants freezes the configured bearer table. Entries without a
// token or principal are dropped rather than treated as wildcards, so a
// half-filled section can never authorize a request.
func newCompetitionGrants(tokens []config.CompetitionTokenConfig) competitionGrants {
	grants := make(competitionGrants, 0, len(tokens))
	for _, entry := range tokens {
		token := strings.TrimSpace(entry.Token)
		principal := strings.TrimSpace(entry.Principal)
		if token == "" || principal == "" {
			continue
		}
		scopes := make(map[string]struct{}, len(entry.Scopes))
		for _, scope := range entry.Scopes {
			if named := strings.TrimSpace(scope); named != "" {
				scopes[named] = struct{}{}
			}
		}
		grants = append(grants, competitionGrant{
			token:  token,
			caller: competitionCaller{principal: principal, scopes: scopes},
		})
	}
	return grants
}

// authenticate compares every configured token in constant time. The response
// is identical for a missing header, an unknown token and a wrong scheme, so a
// caller cannot probe which principals exist.
func (grants competitionGrants) authenticate(header string) (competitionCaller, bool) {
	scheme, credentials, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return competitionCaller{}, false
	}
	credentials = strings.TrimSpace(credentials)
	if credentials == "" {
		return competitionCaller{}, false
	}
	for _, grant := range grants {
		if subtle.ConstantTimeCompare([]byte(grant.token), []byte(credentials)) == 1 {
			return grant.caller, true
		}
	}
	return competitionCaller{}, false
}

type competitionGrants []competitionGrant

type competitionParticipantRequest struct {
	ParticipantRef string  `json:"participantRef" binding:"required,max=128"`
	Name           string  `json:"name" binding:"max=64"`
	AccountRef     *string `json:"accountRef" binding:"omitempty,max=256"`
	Team           *int    `json:"team" binding:"required"`
	Seat           *int    `json:"seat" binding:"omitempty,min=0"`
	Bot            bool    `json:"bot"`
}

type competitionCreateRequest struct {
	RequestID      string                          `json:"requestId" binding:"required,max=128"`
	FixtureID      string                          `json:"fixtureId" binding:"required,max=128"`
	RosterRevision int                             `json:"rosterRevision" binding:"required,min=1"`
	PolicyVersion  string                          `json:"policyVersion" binding:"required,max=64"`
	MaxPlayers     int                             `json:"maxPlayers" binding:"min=0"`
	Participants   []competitionParticipantRequest `json:"participants" binding:"required,min=1,dive"`
}

type competitionRenewRequest struct {
	GrantVersion int `json:"grantVersion" binding:"required,min=1"`
	LeaseSeconds int `json:"leaseSeconds" binding:"omitempty,min=1,max=3600"`
}

// spec converts the validated request into the manager wire shape and reports
// why a frozen roster is unacceptable. Roster defects map to
// cascade_competition_invalid_participants; shape and type errors are already
// handled by the binding tags.
func (r competitionCreateRequest) spec() (backend.CompetitionSpec, string) {
	spec := backend.CompetitionSpec{
		FixtureID:      strings.TrimSpace(r.FixtureID),
		RosterRevision: r.RosterRevision,
		PolicyVersion:  strings.TrimSpace(r.PolicyVersion),
		MaxPlayers:     r.MaxPlayers,
		Participants:   make([]backend.CompetitionParticipant, 0, len(r.Participants)),
	}
	if spec.FixtureID == "" || spec.PolicyVersion == "" {
		return spec, "fixtureId and policyVersion must not be blank"
	}
	if spec.MaxPlayers > 0 && len(r.Participants) > spec.MaxPlayers {
		return spec, "the frozen roster is larger than maxPlayers"
	}
	refs := make(map[string]struct{}, len(r.Participants))
	seats := make(map[int]struct{}, len(r.Participants))
	for _, participant := range r.Participants {
		ref := strings.TrimSpace(participant.ParticipantRef)
		if ref == "" {
			return spec, "every participant needs a non-empty participantRef"
		}
		if _, duplicate := refs[ref]; duplicate {
			return spec, "participantRef \"" + ref + "\" appears twice in the frozen roster"
		}
		refs[ref] = struct{}{}
		team := *participant.Team
		if team < 0 {
			return spec, "team values must not be negative"
		}
		seat := participant.Seat
		if seat != nil {
			if _, duplicate := seats[*seat]; duplicate {
				return spec, "seat " + strconv.Itoa(*seat) + " is claimed by two participants"
			}
			seats[*seat] = struct{}{}
			if spec.MaxPlayers > 0 && *seat >= spec.MaxPlayers {
				return spec, "seat " + strconv.Itoa(*seat) + " is outside the fixture's seat range"
			}
		}
		if participant.Bot && participant.AccountRef != nil {
			return spec, "a bot participant must not carry an accountRef"
		}
		spec.Participants = append(spec.Participants, backend.CompetitionParticipant{
			ParticipantRef: ref,
			Name:           strings.TrimSpace(participant.Name),
			AccountRef:     participant.AccountRef,
			Team:           team,
			Seat:           seat,
			Bot:            participant.Bot,
		})
	}
	return spec, ""
}

// registerCompetitionRoutes mounts the /api/competition control plane. An
// empty grant table still registers the routes: every request is then denied
// with 401 cascade_competition_denied, because silently missing routes would
// tell an unauthenticated caller the surface does not exist.
func registerCompetitionRoutes(engine *gin.Engine, service CompetitionService, tokens []config.CompetitionTokenConfig) {
	if service == nil {
		return
	}
	grants := newCompetitionGrants(tokens)
	group := engine.Group("/api/competition")
	group.Use(func(c *gin.Context) {
		caller, ok := grants.authenticate(c.GetHeader("Authorization"))
		if !ok {
			writeError(c, http.StatusUnauthorized, codeCascadeCompetitionDenied, "a valid competition bearer token is required")
			c.Abort()
			return
		}
		c.Set(competitionCallerKey, caller)
		c.Next()
	})

	rooms := group.Group("/rooms")
	rooms.POST("", func(c *gin.Context) {
		caller, ok := requireCompetitionScope(c, competitionScopeCreate, http.StatusForbidden)
		if !ok {
			return
		}
		var request competitionCreateRequest
		if err := c.ShouldBindJSON(&request); err != nil {
			writeError(c, http.StatusBadRequest, codeInvalidJSONBody, err.Error())
			return
		}
		spec, reason := request.spec()
		if reason != "" {
			writeError(c, http.StatusBadRequest, codeCascadeCompetitionInvalidParticipants, reason)
			return
		}
		raw, status, err := service.ReserveCompetitionRoom(c.Request.Context(), caller.principal, request.RequestID, spec)
		writeCompetition(c, raw, status, err, http.StatusOK)
	})

	rooms.GET("/:reservationId", func(c *gin.Context) {
		caller, ok := requireCompetitionScope(c, competitionScopeControl, http.StatusForbidden)
		if !ok {
			return
		}
		raw, status, err := service.GetCompetitionRoom(c.Request.Context(), caller.principal, c.Param("reservationId"))
		writeCompetition(c, raw, status, err, http.StatusOK)
	})

	rooms.DELETE("/:reservationId", func(c *gin.Context) {
		caller, ok := requireCompetitionScope(c, competitionScopeControl, http.StatusForbidden)
		if !ok {
			return
		}
		raw, status, err := service.DeleteCompetitionRoom(c.Request.Context(), caller.principal, c.Param("reservationId"))
		writeCompetition(c, raw, status, err, http.StatusNoContent)
	})

	rooms.POST("/:reservationId/operations", func(c *gin.Context) {
		caller, ok := requireCompetitionScope(c, competitionScopeControl, http.StatusForbidden)
		if !ok {
			return
		}
		body, ok := competitionRawBody(c)
		if !ok {
			return
		}
		raw, status, err := service.SubmitCompetitionOperation(c.Request.Context(), caller.principal, c.Param("reservationId"), body)
		writeCompetition(c, raw, status, err, http.StatusAccepted)
	})

	rooms.GET("/:reservationId/operations/:operationId", func(c *gin.Context) {
		caller, ok := requireCompetitionScope(c, competitionScopeControl, http.StatusForbidden)
		if !ok {
			return
		}
		raw, status, err := service.GetCompetitionOperation(c.Request.Context(), caller.principal, c.Param("reservationId"), c.Param("operationId"))
		writeCompetition(c, raw, status, err, http.StatusOK)
	})

	// Renewal is the one control-plane route that answers 401 rather than 403
	// when the scope grant is missing, exactly as the contract registers it.
	rooms.POST("/:reservationId/renew", func(c *gin.Context) {
		caller, ok := requireCompetitionScope(c, competitionScopeRenew, http.StatusUnauthorized)
		if !ok {
			return
		}
		var request competitionRenewRequest
		if err := c.ShouldBindJSON(&request); err != nil {
			writeError(c, http.StatusBadRequest, codeInvalidJSONBody, err.Error())
			return
		}
		body := map[string]int{"grantVersion": request.GrantVersion}
		if request.LeaseSeconds > 0 {
			body["leaseSeconds"] = request.LeaseSeconds
		}
		raw, status, err := service.RenewCompetitionRoom(c.Request.Context(), caller.principal, c.Param("reservationId"), body)
		writeCompetition(c, raw, status, err, http.StatusOK)
	})
}

func requireCompetitionScope(c *gin.Context, scope string, deniedStatus int) (competitionCaller, bool) {
	value, exists := c.Get(competitionCallerKey)
	caller, typed := value.(competitionCaller)
	if !exists || !typed {
		writeError(c, http.StatusUnauthorized, codeCascadeCompetitionDenied, "a valid competition bearer token is required")
		return competitionCaller{}, false
	}
	if _, granted := caller.scopes[scope]; !granted {
		writeError(c, deniedStatus, codeCascadeCompetitionDenied, "the competition bearer token lacks scope \""+scope+"\"")
		return competitionCaller{}, false
	}
	return caller, true
}

// competitionRawBody reads a control-plane document without re-encoding it, so
// the typed operation args reach the manager exactly as the caller signed them.
func competitionRawBody(c *gin.Context) (json.RawMessage, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, competitionBodyLimit))
	if err != nil {
		writeError(c, http.StatusBadRequest, codeInvalidJSONBody, "request body could not be read")
		return nil, false
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		writeError(c, http.StatusBadRequest, codeInvalidJSONBody, "request body must be a JSON object")
		return nil, false
	}
	return json.RawMessage(raw), true
}

// competitionBackendCodes translates the manager's UPPER_SNAKE competition
// contract codes into the facade codes registered for /api/competition/*. Any
// other backend error keeps writeForwarded's verbatim behaviour.
var competitionBackendCodes = map[string]competitionFailure{
	"RESERVATION_NOT_FOUND": {status: http.StatusNotFound, code: codeCascadeCompetitionNotFound},
	"GENERATION_MISMATCH":   {status: http.StatusConflict, code: codeCascadeCompetitionGenerationMismatch},
	"REVISION_STALE":        {status: http.StatusConflict, code: codeCascadeCompetitionRevisionStale},
	"GRANT_REVOKED":         {status: http.StatusConflict, code: codeCascadeCompetitionGrantRevoked},
	"OPERATION_ID_CONFLICT": {status: http.StatusConflict, code: codeCascadeCompetitionOperationIDConflict},
	"INVALID_OPERATION":     {status: http.StatusBadRequest, code: codeCascadeCompetitionInvalidOperation},
	"INVALID_PARTICIPANTS":  {status: http.StatusBadRequest, code: codeCascadeCompetitionInvalidParticipants},
	"CAPACITY_UNAVAILABLE":  {status: http.StatusServiceUnavailable, code: codeCascadeCompetitionCapacityUnavailable},
}

func writeCompetition(c *gin.Context, raw []byte, status int, err error, successStatus int) {
	if err != nil {
		if failure, mapped := competitionFacadeError(err); mapped {
			writeError(c, failure.status, failure.code, failure.message)
			return
		}
	}
	writeForwarded(c, raw, status, err, successStatus)
}

func competitionFacadeError(err error) (competitionFailure, bool) {
	switch {
	case errors.Is(err, backend.ErrCompetitionDenied):
		return competitionFailure{status: http.StatusForbidden, code: codeCascadeCompetitionDenied, message: err.Error()}, true
	case errors.Is(err, backend.ErrCompetitionRequestConflict):
		return competitionFailure{status: http.StatusConflict, code: codeCascadeCompetitionOperationIDConflict, message: err.Error()}, true
	case errors.Is(err, backend.ErrCompetitionBadOperation):
		return competitionFailure{status: http.StatusBadRequest, code: codeCascadeCompetitionInvalidOperation, message: err.Error()}, true
	}
	var apiErr *backend.APIError
	if !errors.As(err, &apiErr) {
		return competitionFailure{}, false
	}
	mapped, known := competitionBackendCodes[apiErr.Code]
	if !known {
		return competitionFailure{}, false
	}
	message := apiErr.Message
	if message == "" {
		message = apiErr.Code
	}
	failure := mapped
	failure.message = message
	return failure, true
}
