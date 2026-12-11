package fake_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver/fake"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

func TestCLIDockerParsesInspectUpdateAndEvents(t *testing.T) {
	fexec := fake.NewExec("linux")
	fexec.Handler = func(c driver.Command) (driver.Result, error) {
		joined := strings.Join(c.Argv, " ")
		switch {
		case strings.HasPrefix(joined, "docker ps"):
			return driver.Result{Stdout: "cid-worker-123\n"}, nil
		case strings.HasPrefix(joined, "docker inspect"):
			return driver.Result{Stdout: `[{
				"Id":"cid-worker-123",
				"Name":"/edge-worker",
				"RestartCount":2,
				"State":{"Running":true,"ExitCode":0,"Health":{"Status":"healthy"}},
				"HostConfig":{"NanoCpus":0,"CpuQuota":0,"CpuPeriod":0,"Memory":67108864,"MemorySwap":67108864}
			}]`}, nil
		case strings.HasPrefix(joined, "docker events"):
			return driver.Result{Stdout: `{"Type":"container","Action":"die","time":1797000000,"Actor":{"Attributes":{"exitCode":"137"}}}` + "\n"}, nil
		default:
			return driver.Result{}, nil
		}
	}

	dk := driver.NewCLIDocker(fexec)
	id, err := dk.Resolve(context.Background(), inventory.ResolveSpec{
		ComposeProject: "ar-imms-edge-probe",
		ComposeService: "edge-worker",
	})
	if err != nil || id != "cid-worker-123" {
		t.Fatalf("Resolve: id=%q err=%v", id, err)
	}

	info, err := dk.Inspect(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Running || info.HealthStatus != "healthy" || info.RestartCount != 2 || info.HostConfig.Memory != 67108864 {
		t.Fatalf("unexpected inspect info: %+v", info)
	}

	cpus := 0.15
	if err := dk.Update(context.Background(), id, driver.UpdateResources{CPUs: &cpus}); err != nil {
		t.Fatal(err)
	}
	last := fexec.Runs[len(fexec.Runs)-1].Argv
	if strings.Join(last, " ") != "docker update --cpus 0.15 cid-worker-123" {
		t.Fatalf("unexpected update argv: %v", last)
	}

	evs, err := dk.Events(context.Background(), id, time.Unix(1796999900, 0), time.Unix(1797000100, 0), "die")
	if err != nil || len(evs) != 1 || evs[0].Action != "die" || evs[0].ExitCode != "137" {
		t.Fatalf("unexpected events: %+v err=%v", evs, err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRouterHTTPDispatchesByHost(t *testing.T) {
	rt := driver.NewRouterHTTP(5 * time.Second)
	rt.RegisterHostTransport("ubuntu-vm", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		_, _ = io.WriteString(rec, "from-ubuntu-vm")
		return rec.Result(), nil
	}))

	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:19091/chaos/state", nil)
	resp, err := rt.Do(context.Background(), "ubuntu-vm", req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "from-ubuntu-vm" {
		t.Fatalf("got body %q", string(body))
	}
}
