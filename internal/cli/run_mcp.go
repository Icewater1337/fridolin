package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Icewater1337/fridolin/internal/toolcli"
)

// mcpCmd is `fridolin mcp --run ID`, the MCP server of a brain's run.
func mcpCmd(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return toolcli.RunMCP(ctx, args, os.Stdin, processToolIO())
}

// liveTurnEndCmd is `fridolin live-turn-end`, the Stop hook of a brain's live session.
func liveTurnEndCmd() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return toolcli.LiveTurnEnd(ctx, os.Stdin, processToolIO())
}

// liveGuardCmd is `fridolin live-guard`, the PreToolUse hook of a brain's
// live session on a node.
func liveGuardCmd() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return toolcli.LiveGuard(ctx, os.Stdin, processToolIO())
}

// liveBeatCmd is `fridolin live-beat`, the hook that tells the bridge what
// a brain's live session is at.
func liveBeatCmd() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return toolcli.LiveBeat(ctx, os.Stdin, processToolIO())
}
