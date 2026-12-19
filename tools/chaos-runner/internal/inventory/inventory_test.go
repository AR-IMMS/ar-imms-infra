package inventory

import (
	"math/rand/v2"
	"runtime"
	"testing"
)

const clusterFixture = `apiVersion: chaos.ar-imms/v1
kind: Inventory
metadata: { name: test-cluster }
hosts:
  - name: win-local
    connection: { driver: local }
    labels: { role: host, os: auto, tags: [physical, thermal-capable] }
  - name: ubuntu-vm
    connection: { driver: ssh, address: 10.0.0.21:22, user: arimms, known_hosts: ~/.ssh/known_hosts }
    agent: { path: /usr/local/bin/chaos-runner }
    labels: { role: host, os: linux, tags: [vm] }
  - name: dc-node-02
    connection: { driver: ssh, address: 10.0.0.22:22, user: arimms, known_hosts: ~/.ssh/known_hosts }
    agent: { path: /usr/local/bin/chaos-runner }
    labels: { role: host, os: linux, tags: [physical, thermal-capable] }
containers:
  - name: worker-vm
    host: ubuntu-vm
    resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-worker }
    labels: { role: worker, app: edge-probe }
    network: { proxy: toxiproxy-vm, proxy_name: edge-worker }
  - name: worker-n02
    host: dc-node-02
    resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-worker }
    labels: { role: worker, app: edge-probe }
    network: { proxy: toxiproxy-n02, proxy_name: edge-worker }
  - name: gateway-vm
    host: ubuntu-vm
    resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-gateway }
    labels: { role: gateway, app: edge-probe }
services:
  - name: toxiproxy-vm
    host: ubuntu-vm
    labels: { role: netproxy }
  - name: toxiproxy-n02
    host: dc-node-02
    labels: { role: netproxy }
`

func TestParseOSAutoAndSHA256(t *testing.T) {
	inv, err := Parse([]byte(clusterFixture))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(inv.SHA256) != 64 {
		t.Fatalf("expected 64-char sha256, got %q", inv.SHA256)
	}
	local, ok := inv.HostByName("win-local")
	if !ok || local.Labels.Values["os"] != runtime.GOOS {
		t.Fatalf("expected os:auto to resolve to %s, got %+v", runtime.GOOS, local.Labels)
	}
}

func TestSelectorFanOutAndTagsContains(t *testing.T) {
	inv, err := Parse([]byte(clusterFixture))
	if err != nil {
		t.Fatal(err)
	}

	workers, err := inv.Resolve(Selector{
		Kind:        KindContainer,
		MatchLabels: map[string]string{"role": "worker"},
		Pick:        "all",
		MinMatches:  2,
	}, nil)
	if err != nil {
		t.Fatalf("resolve workers: %v", err)
	}
	if len(workers) != 2 {
		t.Fatalf("expected 2 workers on cluster fan-out, got %d", len(workers))
	}

	thermalHosts, err := inv.Resolve(Selector{
		Kind: KindHost,
		MatchExpressions: []MatchExpression{
			{Key: "tags", Operator: OpContains, Values: []string{"thermal-capable"}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("resolve thermal hosts: %v", err)
	}
	if len(thermalHosts) != 2 {
		t.Fatalf("expected 2 thermal-capable hosts, got %d", len(thermalHosts))
	}
}

func TestSelectorPickSeededDeterminismAndMinMatches(t *testing.T) {
	inv, err := Parse([]byte(clusterFixture))
	if err != nil {
		t.Fatal(err)
	}

	sel := Selector{
		Kind:        KindContainer,
		MatchLabels: map[string]string{"role": "worker"},
		Pick:        "one",
	}
	r1, err := inv.Resolve(sel, rand.New(rand.NewPCG(42, 1)))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := inv.Resolve(sel, rand.New(rand.NewPCG(42, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if r1[0].Name != r2[0].Name {
		t.Fatalf("seeded pick not deterministic: %s vs %s", r1[0].Name, r2[0].Name)
	}

	_, err = inv.Resolve(Selector{
		Kind:        KindContainer,
		MatchLabels: map[string]string{"role": "worker"},
		MinMatches:  5,
	}, nil)
	if err == nil {
		t.Fatal("expected min_matches error")
	}
}

func TestValidateRequiresKnownHostsForSSH(t *testing.T) {
	bad := `apiVersion: chaos.ar-imms/v1
kind: Inventory
metadata: { name: bad-ssh }
hosts:
  - name: vm
    connection: { driver: ssh, address: 10.0.0.21:22, user: arimms }
`
	if _, err := Parse([]byte(bad)); err == nil {
		t.Fatal("expected error when known_hosts is missing for ssh host")
	}
}

func TestHostNodeIDPropagatesToContainersAndSelector(t *testing.T) {
	raw := `apiVersion: chaos.ar-imms/v1
kind: Inventory
metadata: { name: node-id-test }
hosts:
  - name: ovh-01
    node_id: "smoke-ovh-01"
    connection: { driver: local }
    labels: { role: host }
containers:
  - name: worker-01
    host: ovh-01
    resolve: { container_name: edge-worker }
    labels: { role: worker }
`
	inv, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	matches, err := inv.Resolve(Selector{
		Kind:        KindContainer,
		MatchLabels: map[string]string{"node_id": "smoke-ovh-01"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || matches[0].NodeID != "smoke-ovh-01" || matches[0].Name != "worker-01" {
		t.Fatalf("expected container to inherit node_id=smoke-ovh-01, got %+v", matches)
	}
}
