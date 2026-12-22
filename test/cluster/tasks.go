/*
Copyright 2023 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cluster

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
)

var taskListPath = regexp.MustCompile(`^/nodes/([^/]+)/tasks$`)

// NewTaskListClient returns a REST client for cl that also answers
// GET /nodes/{node}/tasks, which fakeapi does not serve, with the fake
// cluster's running tasks. It honors the typefilter and since
// parameters; finished tasks are never listed. Every other request goes
// to cl unchanged.
func NewTaskListClient(t *testing.T, cl *fakeapi.Cluster) *proxmoxrest.Client {
	t.Helper()

	cfg := cl.Client(t).ToRESTConfig()

	upstream, err := url.Parse(cfg.BaseURL)
	if err != nil {
		t.Fatalf("tasks: parsing fake cluster url: %v", err)
	}

	proxy := httputil.NewSingleHostReverseProxy(upstream)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		match := taskListPath.FindStringSubmatch(r.URL.Path)
		if match == nil || r.Method != http.MethodGet {
			proxy.ServeHTTP(w, r)

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"data": runningTasks(cl, match[1], r.URL.Query())})
	}))
	t.Cleanup(srv.Close)

	cfg.BaseURL = srv.URL

	client, err := proxmoxrest.New(cfg)
	if err != nil {
		t.Fatalf("tasks: building client: %v", err)
	}

	return client
}

// runningTasks lists the tasks running on node, read from their UPIDs:
// UPID:{node}:{pid}:{pstart}:{starttime}:{type}:{id}:{user}:.
func runningTasks(cl *fakeapi.Cluster, node string, query url.Values) []map[string]any {
	since, _ := strconv.ParseInt(query.Get("since"), 10, 64) //nolint:errcheck // absent means 0

	list := []map[string]any{}

	for _, upid := range cl.Tasks().Running() {
		parts := strings.Split(upid, ":")
		if len(parts) < 8 || parts[1] != node {
			continue
		}

		start, err := strconv.ParseInt(parts[4], 16, 64)
		if err != nil || start < since {
			continue
		}

		if typ := query.Get("typefilter"); typ != "" && parts[5] != typ {
			continue
		}

		list = append(list, map[string]any{
			"upid":      upid,
			"node":      parts[1],
			"starttime": start,
			"type":      parts[5],
			"id":        parts[6],
			"user":      parts[7],
		})
	}

	return list
}
