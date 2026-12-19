package proxy

import (
	"context"
	"strings"
	"time"

	"cascade/internal/i18n"
)

func (s *session) commandLogout(ctx context.Context, args string) {
	if strings.TrimSpace(args) != "" {
		s.replyCommandUsage("msg.logout_usage")
		return
	}
	owner := s.haUserUUID
	enhanced := s.arenaAdmission != nil
	s.clearLocalSignIn("logged_out")
	if enhanced {
		s.kick(i18n.T(s.locale, "msg.logout_enhanced"))
		_ = s.client.Close()
		return
	}
	if s.hostedEntry != nil {
		defer s.client.Close()
	}
	if owner != "" && s.server.rdb != nil {
		revoke, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := s.server.rdb.RevokeAuthentication(revoke, s.playerID, owner); err != nil {
			s.reply(i18n.T(s.locale, "msg.logout_cache_unavailable"))
			return
		}
	}
	s.reply(i18n.T(s.locale, "msg.logout_done"))
}

func (s *session) clearLocalSignIn(reason string) {
	s.haUserUUID, s.authenticated = "", false
	s.arenaVerified.Store(false)
	s.guidanceIdentity.Store(nil)
	s.roomPromptOpen = false
	s.avalonPrompt = 0
	s.interactiveAuthStage = authPromptIdle
	s.interactiveAuthValue = ""
	s.writeMu.Lock()
	s.dialogs.current = 0
	s.writeMu.Unlock()
	s.server.transfers.cancelSource(s, reason)
	if s.server.hosted != nil {
		s.server.hosted.cancelEntries(s)
	}
}
