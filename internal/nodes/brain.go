package nodes

import (
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

func init() {
	// A brain's session starts a CLI, and stopping one waits for it to go;
	// an attachment's part is up to 8 MiB over the tailnet.
	slowCalls[nodeproto.MethodBrainStart] = 2 * time.Minute
	slowCalls[nodeproto.MethodBrainStop] = 2 * time.Minute
	slowCalls[nodeproto.MethodBrainFile] = 5 * time.Minute
}
