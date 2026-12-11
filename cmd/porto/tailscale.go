package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"

	"github.com/porto-containers/porto/internal/store"
	"github.com/porto-containers/porto/internal/tailscale"
)

const tailscaleUsage = "usage: porto tailscale status | expose <project|port> [--https-port 443] [--funnel] | unexpose <project|port> | unexpose --https-port <port>"

type tailscaleArgs struct {
	Project   string `json:"project,omitempty"`
	Port      int    `json:"port,omitempty"`
	HTTPSPort int    `json:"httpsPort,omitempty"`
	Funnel    bool   `json:"funnel,omitempty"`
}

func parseTailscaleArgs(action string, args []string) (tailscaleArgs, error) {
	fs := flag.NewFlagSet("tailscale "+action, flag.ContinueOnError)
	httpsPort := fs.Int("https-port", 0, "tailnet HTTPS port (default: first free of 443, 8443, 10000...)")
	funnel := false
	if action == "expose" {
		fs.BoolVar(&funnel, "funnel", false, "publish on the public internet through Tailscale Funnel")
	}
	if err := parseInterspersed(fs, args, map[string]bool{"funnel": true}); err != nil {
		return tailscaleArgs{}, err
	}
	parsed := tailscaleArgs{HTTPSPort: *httpsPort, Funnel: funnel}
	switch {
	case fs.NArg() == 1:
		if port, err := strconv.Atoi(fs.Arg(0)); err == nil {
			parsed.Port = port
		} else {
			parsed.Project = fs.Arg(0)
		}
		if action == "unexpose" && parsed.HTTPSPort != 0 {
			return parsed, errors.New(tailscaleUsage)
		}
	case fs.NArg() == 0 && action == "unexpose" && parsed.HTTPSPort != 0:
	default:
		return parsed, errors.New(tailscaleUsage)
	}
	return parsed, nil
}

func tailscaleCmd(db *store.Store, args []string) error {
	if len(args) == 0 {
		args = []string{"status"}
	}
	action := args[0]
	if action == "status" {
		if len(args) != 1 {
			return errors.New(tailscaleUsage)
		}
		if daemonUp() {
			return runtimeGET("/api/integrations/tailscale")
		}
		return tailscaleStatusOffline(db)
	}
	if action != "expose" && action != "unexpose" {
		return errors.New(tailscaleUsage)
	}
	parsed, err := parseTailscaleArgs(action, args[1:])
	if err != nil {
		return err
	}
	if parsed.Funnel {
		fmt.Fprintln(os.Stderr, "porto: warning: Tailscale Funnel publishes this service on the public internet; make sure it has its own authentication")
	}
	if daemonUp() {
		return runtimePOST("/api/integrations/tailscale/"+action, parsed)
	}
	return tailscaleOffline(db, action, parsed)
}

func tailscaleStatusOffline(db *store.Store) error {
	ctx := context.Background()
	status, err := tailscale.New().Status(ctx)
	if err != nil {
		return err
	}
	projects, err := db.ListProjects(ctx)
	if err != nil {
		return err
	}
	tailscale.Annotate(&status, projects)
	return writeOutput(status)
}

func tailscaleOffline(db *store.Store, action string, parsed tailscaleArgs) error {
	ctx := context.Background()
	client := tailscale.New()
	if action == "unexpose" && parsed.Project == "" && parsed.Port == 0 {
		exposure, err := client.Unexpose(ctx, parsed.HTTPSPort)
		if err != nil {
			return err
		}
		return writeOutput(map[string]any{"removed": []tailscale.Exposure{exposure}})
	}
	port := parsed.Port
	if parsed.Project != "" {
		project, err := db.GetProject(ctx, parsed.Project)
		if err != nil {
			return fmt.Errorf("project %q not found", parsed.Project)
		}
		if project.Port <= 0 {
			return fmt.Errorf("project %q has no local port yet; start it first", project.Name)
		}
		port = project.Port
	}
	if action == "unexpose" {
		removed, err := client.UnexposeTarget(ctx, port)
		if err != nil {
			return err
		}
		return writeOutput(map[string]any{"removed": removed})
	}
	exposure, err := client.Expose(ctx, tailscale.ExposeRequest{TargetPort: port, HTTPSPort: parsed.HTTPSPort, Funnel: parsed.Funnel})
	if err != nil {
		return err
	}
	exposure.Project = parsed.Project
	return writeOutput(exposure)
}
