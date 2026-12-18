package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"cascade/internal/config"
	"cascade/internal/transfer"
)

type TransferService interface {
	RequestTransfer(context.Context, transfer.Grant, transfer.Request) (transfer.Receipt, error)
	TransferReceipt(transfer.Grant, string) (transfer.Receipt, error)
	FindTransferSession(transfer.Grant, string) (transfer.Session, error)
}

func WithTransfer(service TransferService, tokens []config.TransferTokenConfig) ProxyOption {
	return func(o *proxyOptions) {
		o.transfer, o.transferTokens = service, tokens
	}
}

func registerTransferRoutes(engine *gin.Engine, service TransferService, tokens []config.TransferTokenConfig) {
	type credential struct {
		hash   [32]byte
		scopes []string
		grant  transfer.Grant
	}
	var grants []credential
	for _, token := range tokens {
		if token.Token != "" && strings.TrimSpace(token.Principal) != "" {
			grants = append(grants, credential{
				hash: sha256.Sum256([]byte(token.Token)), scopes: slices.Clone(token.Scopes),
				grant: transfer.Grant{Principal: token.Principal, Sources: slices.Clone(token.Sources),
					Targets: slices.Clone(token.Targets), Players: slices.Clone(token.Players), Namespaces: slices.Clone(token.Namespaces), LobbyArrivals: token.LobbyArrivals},
			})
		}
	}
	authorize := func(c *gin.Context, scope string) (transfer.Grant, bool) {
		header := c.GetHeader("Authorization")
		scheme, value, ok := strings.Cut(header, " ")
		count := 0
		var matched credential
		if ok && strings.EqualFold(scheme, "Bearer") && value != "" {
			hash := sha256.Sum256([]byte(value))
			for _, entry := range grants {
				if subtle.ConstantTimeCompare(hash[:], entry.hash[:]) == 1 {
					matched = entry
					count++
				}
			}
		}
		switch {
		case count != 1:
			writeError(c, http.StatusUnauthorized, codeInvalidCredentials, "invalid transfer credential")
		case !slices.Contains(matched.scopes, scope):
			writeTransferResult(c, 0, nil, transfer.ErrDenied)
		case service == nil:
			writeTransferResult(c, 0, nil, transfer.ErrUnavailable)
		default:
			return matched.grant, true
		}
		return transfer.Grant{}, false
	}
	engine.POST("/api/transfers", func(c *gin.Context) {
		grant, ok := authorize(c, "request")
		if !ok {
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
		decoder.DisallowUnknownFields()
		var input transfer.Request
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
			writeTransferResult(c, 0, nil, transfer.ErrInvalid)
			return
		}
		receipt, err := service.RequestTransfer(c.Request.Context(), grant, input)
		writeTransferResult(c, http.StatusAccepted, receipt, err)
	})
	engine.GET("/api/transfers/:requestId", func(c *gin.Context) {
		if grant, ok := authorize(c, "read"); ok {
			receipt, err := service.TransferReceipt(grant, c.Param("requestId"))
			writeTransferResult(c, http.StatusOK, receipt, err)
		}
	})
	engine.GET("/api/transfer-sessions/:playerId", func(c *gin.Context) {
		if grant, ok := authorize(c, "read"); ok {
			session, err := service.FindTransferSession(grant, c.Param("playerId"))
			writeTransferResult(c, http.StatusOK, session, err)
		}
	})
}

func writeTransferResult(c *gin.Context, status int, value any, err error) {
	switch {
	case err == nil:
		c.JSON(status, gin.H{"success": true, "message": "ok", "data": value, "meta": errorMeta{RequestID: newRequestID()}})
	case errors.Is(err, transfer.ErrInvalid):
		writeError(c, http.StatusBadRequest, codeInvalidRequest, err.Error())
	case errors.Is(err, transfer.ErrDenied):
		writeError(c, http.StatusForbidden, "cascade_transfer_denied", err.Error())
	case errors.Is(err, transfer.ErrMissing):
		writeError(c, http.StatusNotFound, "cascade_transfer_not_found", err.Error())
	case errors.Is(err, transfer.ErrConflict):
		writeError(c, http.StatusConflict, "cascade_transfer_conflict", err.Error())
	case errors.Is(err, transfer.ErrUnavailable):
		writeError(c, http.StatusServiceUnavailable, codeCascadeBackendUnavailable, err.Error())
	default:
		writeError(c, http.StatusInternalServerError, codeInternalError, "internal error")
	}
}
