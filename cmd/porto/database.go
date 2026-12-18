package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"

	"github.com/porto-containers/porto/internal/postgres"
)

const (
	databaseUsage = "usage: porto database postgres|sqlite <command>"
	postgresUsage = "usage: porto database postgres list|install-operator|create|connection|stop|start|delete [name] --context <name>"
	sqliteUsage   = "usage: porto database sqlite list|create|delete|schema [name|id] [--confirm]"
)

func databaseCmd(args []string) error {
	if len(args) < 2 {
		return errors.New(databaseUsage)
	}
	switch args[0] {
	case "postgres", "postgresql":
		return postgresCmd(args[1], args[2:])
	case "sqlite":
		return sqliteCmd(args[1], args[2:])
	default:
		return errors.New(databaseUsage)
	}
}

func postgresCmd(action string, args []string) error {
	const base = "/api/databases/postgres"
	fs := flag.NewFlagSet("database postgres "+action, flag.ContinueOnError)
	request := postgres.CreateRequest{}
	fs.StringVar(&request.Context, "context", "", "Porto-managed Kubernetes context")
	fs.StringVar(&request.Namespace, "namespace", "default", "Kubernetes namespace")
	reveal, confirm := new(bool), new(bool)
	booleans := map[string]bool{}
	names := 1
	switch action {
	case "list", "install-operator":
		names = 0
	case "create":
		fs.IntVar(&request.Instances, "instances", 1, "PostgreSQL instances, 1 to 9")
		fs.IntVar(&request.StorageGiB, "storage", 1, "GiB of storage per instance")
		fs.StringVar(&request.StorageClass, "storage-class", "", "storage class; defaults to the cluster default")
		fs.StringVar(&request.Database, "database", "app", "initial database")
		fs.StringVar(&request.Owner, "owner", "", "database owner; defaults to the database name")
		fs.IntVar(&request.Version, "version", 0, "PostgreSQL major version; defaults to the operator's choice")
	case "connection":
		reveal = fs.Bool("reveal", false, "include the password")
		booleans["reveal"] = true
	case "delete":
		confirm = fs.Bool("confirm", false, "confirm permanent deletion of the database and its volumes")
		booleans["confirm"] = true
	case "stop", "start":
	default:
		return errors.New(postgresUsage)
	}
	if err := parseInterspersed(fs, args, booleans); err != nil {
		return err
	}
	if fs.NArg() != names || request.Context == "" {
		return errors.New(postgresUsage)
	}
	query := url.Values{"context": {request.Context}}
	path := base + "/clusters/" + url.PathEscape(request.Namespace) + "/" + url.PathEscape(fs.Arg(0))
	switch action {
	case "list":
		return runtimeGET(base + "?" + query.Encode())
	case "install-operator":
		return runtimePOST(base+"/operator", map[string]string{"context": request.Context})
	case "create":
		request.Name = fs.Arg(0)
		return runtimePOST(base+"/clusters", request)
	case "connection":
		if *reveal {
			query.Set("reveal", "true")
		}
		return runtimeGET(path + "/connection?" + query.Encode())
	case "delete":
		return deleteDatabase(path, fs.Arg(0), query, *confirm)
	default:
		return runtimePOST(path+"/"+action+"?"+query.Encode(), nil)
	}
}

func sqliteCmd(action string, args []string) error {
	const base = "/api/databases/sqlite"
	fs := flag.NewFlagSet("database sqlite "+action, flag.ContinueOnError)
	confirm := new(bool)
	names := 1
	switch action {
	case "list":
		names = 0
	case "create", "schema":
	case "delete":
		confirm = fs.Bool("confirm", false, "confirm permanent deletion of the database file")
	default:
		return errors.New(sqliteUsage)
	}
	if err := parseInterspersed(fs, args, map[string]bool{"confirm": true}); err != nil {
		return err
	}
	if fs.NArg() != names {
		return errors.New(sqliteUsage)
	}
	switch action {
	case "list":
		return runtimeGET(base)
	case "create":
		return runtimePOST(base, map[string]string{"name": fs.Arg(0)})
	case "schema":
		return runtimeGET(base + "/schema?" + url.Values{"id": {fs.Arg(0)}}.Encode())
	default:
		return deleteDatabase(base+"/"+url.PathEscape(fs.Arg(0)), fs.Arg(0), url.Values{}, *confirm)
	}
}

func deleteDatabase(path, name string, query url.Values, confirm bool) error {
	if !confirm {
		return fmt.Errorf("deleting %s permanently removes its data; repeat with --confirm", name)
	}
	query.Set("confirm", name)
	return runtimeDELETE(path + "?" + query.Encode())
}
