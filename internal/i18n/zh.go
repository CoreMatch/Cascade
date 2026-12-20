package i18n

// zhMessages 与 enMessages 一一对应；键集合必须保持一致。
var zhMessages = map[string]string{
	"msg.command_help":     "输入 /help 查看可用命令。",
	"msg.usage.rooms":      "用法：/rooms",
	"msg.usage.whoami":     "用法：/whoami",
	"msg.battleroom_empty": "聊天命令以 / 开头。当前没有其他可加入的房间，可用 /rooms 再查看。",
	"msg.battleroom_rooms": "聊天命令以 / 开头。可加入的房间：%s。使用 /goto %s 加入，或用 /rooms 查看全部房间。",
	"msg.unknown_command":  "未知命令。输入 /help 查看可用命令。",
	"msg.chat_sign_in":     "请在 %s 注册，然后输入 /login 打开登录弹窗，登录后再聊天。",
	// --- 聊天限流 ---
	"msg.rate_limit": "消息发送过快，请稍后再试。",

	// --- Armorial 认证 ---
	"msg.ha_not_configured":        "认证服务未配置。",
	"msg.already_authenticated":    "你已经认证过了。",
	"msg.auth_failed_service":      "认证失败: 服务不可用。",
	"msg.auth_failed_creds":        "认证失败: 用户名或密码错误。",
	"msg.logout_usage":             "用法: /logout",
	"msg.logout_done":              "你已退出登录。",
	"msg.logout_cache_unavailable": "你已退出当前连接的登录。服务器暂时无法清除记住的登录状态。",
	"msg.logout_enhanced":          "你已退出本次增强连接。",
	"msg.auth_success":             "认证成功。",
	"msg.login_usage":              "用法: /login <邮箱/用户名> <密码>",

	// --- Armorial 账号认领 ---
	"msg.claim_usage":            "用法: /claim <新密码> <邮箱>",
	"msg.claim_already":          "你的账号已经被认领过了。",
	"msg.claim_not_found":        "未找到你的账号记录。",
	"msg.claim_pwd_too_short":    "密码长度至少 6 位。",
	"msg.claim_captcha_required": "请在注册页面完成验证码，然后使用 /login 登录。",
	"msg.claim_invalid_email":    "请在 /claim 中输入有效的邮箱地址。",
	"msg.claim_short_name":       "注册时，游戏用户名至少需要 3 个字符。",
	"msg.claim_account_exists":   "邮箱或用户名已被注册。已有账号请使用 /login 登录。",
	"msg.claim_failed":           "认领失败: %s",
	"msg.claim_bind_failed":      "绑定失败: %s",
	"msg.claim_success":          "认领成功！你的游戏账号已关联到 Armorial 账号。",
	"msg.claim_email":            "邮箱: %s",
	"msg.claim_remember":         "请记住你的登录信息！",

	// --- 认证状态 ---
	"msg.whoami_authenticated": "状态: 已认证",
	"msg.whoami_uuid":          "Armorial UUID: %s",
	"msg.whoami_guest":         "状态: 未认证 (游客)",
	"msg.whoami_hint":          "使用 /login <邮箱> <密码> 登录",

	// --- 语言 ---
	"msg.usage.lang":   "用法: /lang <en|zh>",
	"msg.lang_changed": "语言已切换为中文。",

	// --- 大厅跳转 ---
	"msg.usage.goto":         "用法: /goto <房间码>  (用 /rooms 查看)",
	"msg.jump_disabled":      "本代理未配置大厅跳转。",
	"msg.goto_not_found":     "未找到房间码为 %s 的房间",
	"msg.goto_no_jump":       "房间 %s 未配置跳转入口。",
	"msg.goto_ok":            "正在跳转到 %s ...",
	"lobby.room_unavailable": "该房间已不可用。",
	"lobby.enter_code":       "输入房间码加入。",
	"lobby.next_page":        "list  更多房间",
	"lobby.stay":             "0  留在大厅",
	"hosted.new":             "new  创建仅凭邀请码进入的房间",
	"hosted.full":            "建房名额暂满，你仍可加入现有房间。",
	"hosted.starting":        "正在创建房间…",
	"hosted.unavailable":     "暂时无法创建房间，请重试。",
	"hosted.invitation":      "房间码：%s。可分享给好友，或输入 /publish 将房间公开到大厅。",
	"invitation.code":        "邀请码：%s",
	"hosted.listed":          "房间 %s 已公开到大厅。",
	"hosted.publish_denied":  "只有已进入房间的房主可以使用 /publish。",
	"msg.rooms_empty":        "当前没有可用房间。",
	"msg.rooms_header":       "房间列表 (用 /goto <房间码> 加入):",
	"msg.rooms_line":         "%s | %s | %d/%d 玩家",

	// --- MCA 对局路由 (按成局分配转向, 复用 /goto 的跳转机制) ---
	"msg.route_ok":             "匹配成功！正在送你进入对局服务器...",
	"msg.route_no_room":        "当前对局暂无可用房间，你留在大厅，请稍后再试。",
	"msg.route_no_target":      "匹配成功，但未提供游戏服务器地址，请联系管理员。",
	"msg.route_unknown_target": "匹配成功，但代理未配置对应的游戏服务器，请联系管理员。",
	"msg.route_target_unready": "无法进入对局：目标服务器未就绪，请稍后重试。",
	"msg.route_no_jump":        "无法进入对局：目标服务器未配置跳转入口，请联系管理员。",
	"msg.route_denied":         "无法进入对局：%s",
}
