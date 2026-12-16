package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"cascade/internal/auth"
	"cascade/internal/database"
)

const arenaBindingDecisionScope = "rw_binding_decide"

type rwArenaDecisionStore interface {
	ApplyRWArenaBindingDecision(attemptID, coreUUID, decision string) (string, error)
}

type arenaBindingDecisionOptions struct {
	verify    func(context.Context, string, string, string) error
	principal string
	store     rwArenaDecisionStore
}

func WithArenaBindingDecision(verifier *auth.ArenaServiceVerifier, principal string, store database.Store) ProxyOption {
	return func(options *proxyOptions) {
		if verifier != nil && principal != "" && store != nil {
			options.arenaBinding = arenaBindingDecisionOptions{
				verify: verifier.Verify, principal: principal, store: store,
			}
		}
	}
}

func (o arenaBindingDecisionOptions) decide(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	header := c.Request.Header.Values("Authorization")
	if o.verify == nil || o.store == nil || len(header) != 1 {
		writeError(c, http.StatusUnauthorized, "rw_auth_refused", "Arena service credential required")
		return
	}
	scheme, token, ok := strings.Cut(header[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,\r\n") {
		writeError(c, http.StatusUnauthorized, "rw_auth_refused", "Arena service credential required")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 4*time.Second)
	defer cancel()
	if err := o.verify(ctx, token, o.principal, arenaBindingDecisionScope); err != nil {
		if errors.Is(err, auth.ErrArenaServiceDenied) {
			writeError(c, http.StatusForbidden, "rw_auth_refused", "Arena service credential refused")
		} else {
			writeError(c, http.StatusServiceUnavailable, "rw_dependency_unavailable", "Arena credential verifier unavailable")
		}
		return
	}
	attemptID, coreUUID, decision, ok := decodeArenaBindingDecision(c)
	if !ok {
		return
	}
	state, err := o.store.ApplyRWArenaBindingDecision(attemptID, coreUUID, decision)
	switch {
	case errors.Is(err, database.ErrRWArenaBindingInvalid):
		writeError(c, http.StatusBadRequest, "rw_request_invalid", "RW binding decision is invalid")
	case errors.Is(err, database.ErrRWArenaBindingUnknown):
		writeError(c, http.StatusNotFound, "rw_attempt_unknown", "RW binding attempt is unavailable")
	case errors.Is(err, database.ErrRWArenaBindingExpired):
		writeError(c, http.StatusGone, "rw_attempt_expired", "RW binding attempt has expired")
	case errors.Is(err, database.ErrRWArenaBindingConflict):
		c.JSON(http.StatusOK, gin.H{
			"success": true, "message": "", "data": gin.H{"state": "conflict"},
			"meta": errorMeta{RequestID: newRequestID()},
		})
	case err != nil:
		writeError(c, http.StatusServiceUnavailable, "rw_dependency_unavailable", "RW binding decision could not be persisted")
	case err == nil && (state == "confirmed" || state == "cancelled" || state == "expired" || state == "conflict"):
		c.JSON(http.StatusOK, gin.H{
			"success": true, "message": "", "data": gin.H{"state": state},
			"meta": errorMeta{RequestID: newRequestID()},
		})
	default:
		writeError(c, http.StatusServiceUnavailable, "rw_dependency_unavailable", "RW binding decision returned an invalid state")
	}
}

func decodeArenaBindingDecision(c *gin.Context) (string, string, string, bool) {
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		writeError(c, http.StatusBadRequest, "rw_request_invalid", "Content-Type must be application/json")
		return "", "", "", false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10))
	if err != nil || !utf8.Valid(raw) {
		writeError(c, http.StatusBadRequest, "rw_request_invalid", "RW binding decision body is invalid")
		return "", "", "", false
	}
	fields, err := strictArenaJSONObject(raw)
	if err != nil || len(fields) != 3 {
		writeError(c, http.StatusBadRequest, "rw_request_invalid", "RW binding decision body is invalid")
		return "", "", "", false
	}
	for key := range fields {
		if key != "attempt_id" && key != "core_uuid" && key != "decision" {
			writeError(c, http.StatusBadRequest, "rw_request_invalid", "RW binding decision body is invalid")
			return "", "", "", false
		}
	}
	var attemptID, coreUUID, decision string
	if json.Unmarshal(fields["attempt_id"], &attemptID) != nil ||
		json.Unmarshal(fields["core_uuid"], &coreUUID) != nil ||
		json.Unmarshal(fields["decision"], &decision) != nil ||
		attemptID == "" || coreUUID == "" || (decision != "confirm" && decision != "cancel") {
		writeError(c, http.StatusBadRequest, "rw_request_invalid", "RW binding decision body is invalid")
		return "", "", "", false
	}
	return attemptID, coreUUID, decision, true
}

func strictArenaJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("expected object")
	}
	fields := make(map[string]json.RawMessage, 3)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, errors.New("invalid object key")
		}
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate object key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, errors.New("unterminated object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON document")
	}
	return fields, nil
}
