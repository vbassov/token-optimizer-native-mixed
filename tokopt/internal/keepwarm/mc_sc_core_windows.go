//go:build windows

package keepwarm

import (
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// McScEnv is what the subagent-cache and recommendations commands share.
type McScEnv struct {
	C  *settings.SsCtx
	E  *store.ColEnv
	Dk *DkModCtx

	// verdict, when set, is the verdict file as the pending scan will leave
	// it (the recommendations refresh judges before it writes).
	Verdict     pyx.JsonObj
	HaveVerdict bool
}

func (x *McScEnv) Line(s string) { x.C.Out.WriteString(s + "\n") }

// McScWith runs fn with the command context; every panic is a hand-off.
// Output is buffered and written only when fn returns.
func McScWith(args []string, fn func(x *McScEnv, rest []string) int) (code int) {
	if !platform.PtLocalHost() {
		return AvNoPort(AvWhyRemoteHost) // _subagent_cache_claude_only() is False
	}
	root, rest := DmCLIFlags(args)
	c, ok := DmCLIContext(root)
	if !ok {
		return AvNoPort("a Claude home, snapshot directory or plugin root that does not resolve")
	}
	e, ok := NewColEnvLive(time.Now())
	if !ok {
		return AvNoPort("a home directory that does not resolve")
	}
	e.Warn = func(s string) { c.Warn(s) }
	e.Out = nil
	x := &McScEnv{C: c, E: e, Dk: &DkModCtx{E: e, Snap: e.SnapDir}}
	defer func() {
		if r := recover(); r != nil {
			switch v := r.(type) {
			case McBroken:
				_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), c.Err.String()+"[Token Optimizer] error: "+v.Why+"\n")
				code = 1
			default:
				code = AvNoPort(McPanicWhy(r))
			}
		}
	}()
	code = fn(x, rest)
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), c.Out.String())
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), c.Err.String())
	return code
}
