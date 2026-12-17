package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"cascade/internal/auth"
	"cascade/internal/backend"

	"github.com/gin-gonic/gin"
)

type ArenaLobbyProjection struct {
	backend.ArenaLobbyObservation
	ArmorialIssuer string `json:"-"`
	Deployment     string `json:"deployment_id"`
	Lobby          string `json:"lobby_id"`
	Enhanced       bool   `json:"enhanced"`
	TransferPorts  []int  `json:"transfer_ports"`
}

type arenaLobbyOptions struct {
	verify     func(context.Context, string, string, string) error
	projection func() (ArenaLobbyProjection, error)
	principal  string
}

func WithArenaLobby(verifier *auth.ArenaServiceVerifier, principal string, projection func() (ArenaLobbyProjection, error)) ProxyOption {
	return func(options *proxyOptions) {
		if verifier != nil && projection != nil && principal != "" {
			options.arenaLobby = arenaLobbyOptions{verifier.Verify, projection, principal}
		}
	}
}

func (o arenaLobbyOptions) read(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	header := c.Request.Header.Values("Authorization")
	if o.verify == nil || len(header) != 1 {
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
	if err := o.verify(ctx, token, o.principal, "rw_lobby_read"); err != nil {
		if errors.Is(err, auth.ErrArenaServiceDenied) {
			writeError(c, http.StatusForbidden, "rw_auth_refused", "Arena service credential refused")
		} else {
			writeError(c, http.StatusServiceUnavailable, "rw_dependency_unavailable", "Arena credential verifier unavailable")
		}
		return
	}
	data, err := o.projection()
	if err != nil {
		writeError(c, http.StatusServiceUnavailable, "rw_dependency_unavailable", "Lobby observation unavailable")
		return
	}
	if data.ArmorialIssuer != "" {
		c.Header("X-Armorial-RW-Issuer", data.ArmorialIssuer)
		c.Header("X-Armorial-RW-Verification-Version", "2")
	}
	if data.TransferPorts == nil {
		data.TransferPorts = []int{}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true, "message": "", "data": data, "meta": errorMeta{RequestID: newRequestID()},
	})
}
