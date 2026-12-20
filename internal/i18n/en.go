package i18n

// enMessages holds every user-visible string the edge proxy sends through
// chat. The relay-era moderation/game-flow messages were deleted with the
// rest of the pivot leftovers (knowledge entry 0001): rooms, lobby state,
// and game protocol behavior belong to the backend.
var enMessages = map[string]string{
	"msg.command_help":     "Type /help to see available commands.",
	"msg.usage.rooms":      "Usage: /rooms",
	"msg.usage.whoami":     "Usage: /whoami",
	"msg.battleroom_empty": "Start commands with / in chat. No other rooms are available. Use /rooms to check again.",
	"msg.battleroom_rooms": "Start commands with / in chat. Available rooms: %s. Use /goto %s to join or /rooms to see all rooms.",
	"msg.unknown_command":  "Unknown command. Type /help to see available commands.",
	"msg.chat_sign_in":     "Register at %s, then use /login to open the sign-in dialog before chatting.",
	// --- Chat rate limiting ---
	"msg.rate_limit": "You are sending messages too fast, please try again later.",

	// --- Armorial Authentication ---
	"msg.ha_not_configured":        "Authentication service is not configured.",
	"msg.already_authenticated":    "You are already authenticated.",
	"msg.auth_failed_service":      "Authentication failed: service unavailable.",
	"msg.auth_failed_creds":        "Authentication failed: incorrect username or password.",
	"msg.logout_usage":             "Usage: /logout",
	"msg.logout_done":              "You are signed out.",
	"msg.logout_cache_unavailable": "Signed out here. The server could not clear remembered sign-in.",
	"msg.logout_enhanced":          "Signed out of this Enhanced connection.",
	"msg.auth_success":             "Authentication successful.",
	"msg.login_usage":              "Usage: /login <email/username> <password>",

	// --- Armorial account claim ---
	"msg.claim_usage":            "Usage: /claim <new password> <email>",
	"msg.claim_already":          "Your account has already been claimed.",
	"msg.claim_not_found":        "Your account record was not found.",
	"msg.claim_pwd_too_short":    "Password must be at least 6 characters.",
	"msg.claim_captcha_required": "Complete the captcha on the registration page, then sign in with /login.",
	"msg.claim_invalid_email":    "Enter a valid email address in /claim.",
	"msg.claim_short_name":       "Your game username must be at least 3 characters to register.",
	"msg.claim_account_exists":   "The email address or username is already registered. Use /login for an existing account.",
	"msg.claim_failed":           "Claim failed: %s",
	"msg.claim_bind_failed":      "Binding failed: %s",
	"msg.claim_success":          "Claim successful! Your game account is now linked to an Armorial account.",
	"msg.claim_email":            "Email: %s",
	"msg.claim_remember":         "Please remember your login credentials!",

	// --- Auth status ---
	"msg.whoami_authenticated": "Status: Authenticated",
	"msg.whoami_uuid":          "Armorial UUID: %s",
	"msg.whoami_guest":         "Status: Unauthenticated (Guest)",
	"msg.whoami_hint":          "Use /login <email> <password> to log in",

	// --- Language ---
	"msg.usage.lang":   "Usage: /lang <en|zh>",
	"msg.lang_changed": "Language changed to English.",

	// --- Lobby jump ---
	"msg.usage.goto":         "Usage: /goto <room code>  (see /rooms)",
	"msg.jump_disabled":      "Lobby jump is not configured on this proxy.",
	"msg.goto_not_found":     "No room found with code: %s",
	"msg.goto_no_jump":       "Room %s has no jump entry configured.",
	"msg.goto_ok":            "Jumping to %s ...",
	"lobby.room_unavailable": "That room is unavailable.",
	"lobby.enter_code":       "Enter a room code to join.",
	"lobby.next_page":        "list  More rooms",
	"lobby.stay":             "0  Stay in lobby",
	"hosted.new":             "new  Create a room by invitation code",
	"hosted.full":            "All room slots are in use. You can still join a room.",
	"hosted.starting":        "Starting your room…",
	"hosted.unavailable":     "Could not start a room. Please try again.",
	"hosted.invitation":      "Room code: %s. Share it with friends or type /publish to list your room in the lobby.",
	"invitation.code":        "Invitation code: %s",
	"hosted.listed":          "Room %s is now listed in the lobby.",
	"hosted.publish_denied":  "Only the host of an active room can use /publish.",
	"msg.rooms_empty":        "No rooms available.",
	"msg.rooms_header":       "Rooms (join with /goto <code>):",
	"msg.rooms_line":         "%s | %s | %d/%d players",

	// --- MCA match routing (assignment-driven, same jump mechanism as /goto) ---
	"msg.route_ok":             "Match found! Sending you to the game server...",
	"msg.route_no_room":        "Your match has no available room right now, you stay in the lobby. Please try again later.",
	"msg.route_no_target":      "Match found, but no game server address was provided. Please contact an administrator.",
	"msg.route_unknown_target": "Match found, but the proxy has no configuration for the target game server. Please contact an administrator.",
	"msg.route_target_unready": "Cannot enter the match: the target server is not ready. Please try again later.",
	"msg.route_no_jump":        "Cannot enter the match: the target server has no jump entry configured. Please contact an administrator.",
	"msg.route_denied":         "Cannot enter the match: %s",
}
