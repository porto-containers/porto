package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/porto-containers/porto/internal/config"
)

func TestDatabaseCLIRequests(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	var method, target, body string
	http.DefaultTransport = scalingRoundTripper(func(request *http.Request) (*http.Response, error) {
		reply := "{}"
		if request.URL.Path == "/api/health" {
			reply = fmt.Sprintf(`{"status":"ok","apiVersion":%d}`, config.APIVersion)
		} else {
			method, target, body = request.Method, request.URL.RequestURI(), ""
			if request.Body != nil {
				data, err := io.ReadAll(request.Body)
				if err != nil {
					return nil, err
				}
				body = string(data)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	for command, want := range map[string][3]string{
		"postgres list --context porto-dev":                                        {"GET", "/api/databases/postgres?context=porto-dev", ""},
		"postgres install-operator --context porto-dev":                            {"POST", "/api/databases/postgres/operator", `"context":"porto-dev"`},
		"postgres create orders --context porto-dev --instances 3":                 {"POST", "/api/databases/postgres/clusters", `"name":"orders","instances":3`},
		"postgres connection orders --reveal --namespace shop --context porto-dev": {"GET", "/api/databases/postgres/clusters/shop/orders/connection?context=porto-dev&reveal=true", ""},
		"postgres stop orders --context porto-dev":                                 {"POST", "/api/databases/postgres/clusters/default/orders/stop?context=porto-dev", ""},
		"postgres delete orders --confirm --context porto-dev":                     {"DELETE", "/api/databases/postgres/clusters/default/orders?confirm=orders&context=porto-dev", ""},
		"postgres delete orders --confirm --erase-data --context porto-dev":        {"DELETE", "/api/databases/postgres/clusters/default/orders?confirm=orders&context=porto-dev&eraseData=true", ""},
		"postgres restore orders --namespace shop --context porto-dev":             {"POST", "/api/databases/postgres/retained/shop/orders/restore?context=porto-dev", ""},
		"postgres erase orders --confirm --context porto-dev":                      {"DELETE", "/api/databases/postgres/retained/default/orders?confirm=orders&context=porto-dev", ""},
		"sqlite list":                   {"GET", "/api/databases/sqlite", ""},
		"sqlite create notes":           {"POST", "/api/databases/sqlite", `"name":"notes"`},
		"sqlite schema discovered:4":    {"GET", "/api/databases/sqlite/schema?id=discovered%3A4", ""},
		"sqlite delete notes --confirm": {"DELETE", "/api/databases/sqlite/notes?confirm=notes", ""},
	} {
		t.Run(command, func(t *testing.T) {
			if err := databaseCmd(strings.Fields(command)); err != nil {
				t.Fatal(err)
			}
			if method != want[0] || target != want[1] || !strings.Contains(body, want[2]) {
				t.Fatalf("sent %s %s %s", method, target, body)
			}
		})
	}
}

func TestDatabaseCLIRejectsIncompleteCommands(t *testing.T) {
	for command, want := range map[string]string{
		"":                                    "usage:",
		"mysql list":                          "usage:",
		"postgres list":                       "usage:",
		"postgres create --context porto-dev": "usage:",
		"sqlite rename notes":                 "usage:",
		"sqlite delete notes":                 "--confirm",
		"postgres delete orders --context porto-dev":              "keeps its volumes",
		"postgres delete orders --erase-data --context porto-dev": "permanently",
		"postgres erase orders --context porto-dev":               "--confirm",
	} {
		if err := databaseCmd(strings.Fields(command)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q error = %v", command, err)
		}
	}
}
