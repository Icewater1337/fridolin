package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/Icewater1337/fridolin/internal/nodeagent"
	"github.com/Icewater1337/fridolin/internal/version"
)

// machineSecrets are the host deps of `fridolin core secrets` with the
// sealed store of the box in dir, for a box that is a whole machine: it
// has no host around it that could keep them. ok is false for any other
// node.
func machineSecrets(dir string, env coreEnv) (d hostDeps, ok bool, err error) {
	cfg, err := nodeagent.LoadConfig(dir)
	if err != nil || !cfg.Box.Machine() {
		return hostDeps{}, false, nil
	}
	key, err := nodeagent.LoadKey(dir)
	if err != nil {
		return hostDeps{}, true, err
	}
	k, err := nodeagent.CoreSecretsKey(key)
	if err != nil {
		return hostDeps{}, true, err
	}
	d = defaultHostDeps(env)
	d.secrets, d.secretsPlace = nodeagent.BoxSecretStore(dir, k), "this node's sealed store"
	return d, true, nil
}

// nodeAdopt is `fridolin node core-host adopt`: on a machine whose own
// core ran without a node, the node that joined it runs that core from
// its next start on, as if a move had brought it. What the core had in
// its environment of the host secrets goes into the node's store, and the
// keys that core start makes elsewhere are made here.
func nodeAdopt(dir string, env coreEnv) error {
	d, ok, err := machineSecrets(dir, env)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("only for a node that is a whole machine (join --box-system): elsewhere fridolin core start runs the core, and a core move brings it")
	}
	if env.getenv(nodeagent.BoxCoreEnv) != "1" {
		return errors.New(nodeagent.BoxCoreEnv + " is not set: this node may not run a core")
	}
	if role, err := nodeagent.LoadCoreRole(dir); err != nil {
		return err
	} else if role == nodeagent.RoleCore {
		fmt.Fprintln(env.stdout, "This node runs the core already.")
		return nil
	}
	dataDir := env.getenv("FRIDOLIN_HOME")
	if dataDir == "" || pathKindOf(filepath.Join(dataDir, "config.json")) != "file" {
		return fmt.Errorf("no core's data in FRIDOLIN_HOME (%q)", dataDir)
	}
	for _, s := range containerSecrets {
		v := env.getenv(s.env)
		if v == "" {
			continue
		}
		have, err := d.secrets.Has(s.secret)
		if err != nil {
			return err
		}
		if !have {
			if err := d.secrets.Set(s.secret, v); err != nil {
				return err
			}
		}
	}
	if _, err := containerSecretEnv(d, env.stderr, true); err != nil {
		return err
	}
	if err := nodeagent.AdoptCore(dir); err != nil {
		return err
	}
	fmt.Fprintf(env.stdout, "From its next start on this node runs the core in %s. Stop what runs it now first: two must never run on the same data.\n", dataDir)
	return nil
}

// nodeCoreExport is `fridolin node core-host export`: the export of the
// core that this node runs, with the secrets of the node's store. A first
// move needs one, and a whole machine has no host around it that could
// run fridolin core export.
func nodeCoreExport(dir string, env coreEnv) error {
	if _, ok, err := machineSecrets(dir, env); err != nil {
		return err
	} else if !ok {
		return errors.New("only for a node that is a whole machine (join --box-system): elsewhere it is fridolin core export")
	}
	if role, err := nodeagent.LoadCoreRole(dir); err != nil {
		return err
	} else if role != nodeagent.RoleCore {
		return errors.New("this node does not run the core")
	}
	a, err := nodeagent.Load(dir, version.String())
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := boxCoreRunner(a, exe, dir); err != nil {
		return err
	}
	bc, ok := a.CoreRunner.(*nodeagent.BoxCore)
	if !ok {
		return errors.New(nodeagent.BoxCoreEnv + " is not set: this node may not run a core")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out, err := bc.ExportNow(ctx)
	if out != "" {
		fmt.Fprintln(env.stdout, out)
	}
	return err
}

// processEnv is the process's own coreEnv.
func processEnv(stdout, stderr io.Writer) coreEnv {
	return coreEnv{environ: os.Environ(), stdin: os.Stdin, stdout: stdout, stderr: stderr, term: stdinTerminal()}
}
