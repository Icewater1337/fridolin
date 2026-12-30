package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Icewater1337/fridolin/internal/app"
	"github.com/Icewater1337/fridolin/internal/controlcli"
	"github.com/Icewater1337/fridolin/internal/disk"
)

const diskUsage = `fridolin disk — how full the disks of the core and its nodes are

Usage:
  fridolin disk status [--json]
                              each disk's free space and level, and what its last
                              cleanup deleted
  fridolin disk clean [--all] [--dry-run] [--json]
                              clean up every disk now, however full it is:
                              leftovers nobody used for a day, with --all every
                              cache that can be made again; --dry-run only
                              reports, whatever disk.dry_run says

Large build folders go only when you say yes to the question the bridge asks
once a disk is tight (docs/DISK.md). With no bridge running, status prints
what it last saw.

Flags:
  --config PATH     config file (default: $FRIDOLIN_CONFIG, else
                    ~/.fridolin/config.json)
`

func diskCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, diskUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("disk "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", configFlagHelp)
	asJSON := fs.Bool("json", false, "print JSON")
	all := fs.Bool("all", false, "clean: every cache that can be made again")
	dry := fs.Bool("dry-run", false, "clean: only report")
	switch err := fs.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "fridolin disk %s takes no arguments, got %q\n", sub, fs.Args())
		return 2
	}
	cfg, err := app.LoadExistingConfig(configPath(*cfgPath))
	if err != nil {
		fmt.Fprintf(stderr, "loading config: %v\n", err)
		return 1
	}
	var raw json.RawMessage
	switch sub {
	case "status":
		err = controlcli.DashboardCall(cfg, "fridolin disk", http.MethodGet, "/api/disk", nil, &raw, 30*time.Second)
		if errors.Is(err, controlcli.ErrBridgeDown) {
			data, ferr := app.ReadDiskFile(cfg.DataDir, os.ReadFile)
			if ferr != nil {
				fmt.Fprintf(stderr, "%v, and it wrote nothing here yet (%v)\n", err, ferr)
				return 1
			}
			fmt.Fprintf(stderr, "%v; this is what it last saw:\n", err)
			raw, err = data, nil
		}
	case "clean":
		body := map[string]any{"all": *all, "dry_run": *dry}
		err = controlcli.DashboardCall(cfg, "fridolin disk", http.MethodPost, "/api/disk/clean", body, &raw, 30*time.Minute)
	default:
		fmt.Fprintf(stderr, "unknown disk command %q\n\n%s", sub, diskUsage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		fmt.Fprintln(stdout, string(raw))
		return 0
	}
	var st struct {
		Volumes []disk.Volume `json:"volumes"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprint(stdout, disk.Text(st.Volumes, time.Now()))
	return 0
}
