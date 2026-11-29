package commands

import (
	"context"
	"fmt"
	"strings"

	"github.com/sirajju/whatsapp-bot-with-ai/internal/adguard"
	"github.com/sirajju/whatsapp-bot-with-ai/internal/router"
)

// NetBlock — owner: !netblock <client-name>
// Adds `||*^$client='<name>'` to AdGuard's user_rules. Every DNS query from
// that client (identified in AdGuard by MAC/IP/name) will be NXDOMAIN'd.
func NetBlock(ag *adguard.Client) router.Handler {
	return func(ctx context.Context, env *router.Env) error {
		if !env.IsOwner {
			return sendText(ctx, env.Cli, env.Chat, "owner only")
		}
		if ag == nil {
			return sendText(ctx, env.Cli, env.Chat, "owner: AdGuard not configured (set ADGUARD_USER/ADGUARD_PASSWORD in .env)")
		}
		if len(env.Args) < 1 {
			return sendText(ctx, env.Cli, env.Chat, "usage: !netblock <client-name>\n(name must match what you called it in AdGuard → Client settings)")
		}
		name := strings.TrimSpace(env.Args[0])
		changed, err := ag.Block(ctx, name)
		if err != nil {
			return sendText(ctx, env.Cli, env.Chat, "adguard: "+err.Error())
		}
		if !changed {
			return sendText(ctx, env.Cli, env.Chat, "🔒 "+name+" is already blocked")
		}
		return sendText(ctx, env.Cli, env.Chat, "🔒 blocked "+name)
	}
}

// NetUnblock — owner: !netunblock <client-name>
func NetUnblock(ag *adguard.Client) router.Handler {
	return func(ctx context.Context, env *router.Env) error {
		if !env.IsOwner {
			return sendText(ctx, env.Cli, env.Chat, "owner only")
		}
		if ag == nil {
			return sendText(ctx, env.Cli, env.Chat, "owner: AdGuard not configured (set ADGUARD_USER/ADGUARD_PASSWORD in .env)")
		}
		if len(env.Args) < 1 {
			return sendText(ctx, env.Cli, env.Chat, "usage: !netunblock <client-name>")
		}
		name := strings.TrimSpace(env.Args[0])
		changed, err := ag.Unblock(ctx, name)
		if err != nil {
			return sendText(ctx, env.Cli, env.Chat, "adguard: "+err.Error())
		}
		if !changed {
			return sendText(ctx, env.Cli, env.Chat, "🔓 "+name+" wasn't blocked")
		}
		return sendText(ctx, env.Cli, env.Chat, "🔓 unblocked "+name)
	}
}

// NetBlocks — owner: !netblocks. Lists everyone caught by a client-catch-all
// rule right now.
func NetBlocks(ag *adguard.Client) router.Handler {
	return func(ctx context.Context, env *router.Env) error {
		if !env.IsOwner {
			return sendText(ctx, env.Cli, env.Chat, "owner only")
		}
		if ag == nil {
			return sendText(ctx, env.Cli, env.Chat, "owner: AdGuard not configured")
		}
		names, err := ag.Blocked(ctx)
		if err != nil {
			return sendText(ctx, env.Cli, env.Chat, "adguard: "+err.Error())
		}
		if len(names) == 0 {
			return sendText(ctx, env.Cli, env.Chat, "no clients currently blocked")
		}
		return sendText(ctx, env.Cli, env.Chat, fmt.Sprintf("🔒 blocked (%d):\n• %s", len(names), strings.Join(names, "\n• ")))
	}
}
