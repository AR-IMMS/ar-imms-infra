package main

import (
	"fmt"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

func buildEnv(inv *inventory.Inventory, promURL string) (*fault.StaticEnv, func(), error) {
	execs := make(map[string]driver.Exec, len(inv.Hosts))
	dockers := make(map[string]driver.Docker, len(inv.Hosts))
	httpRouter := driver.NewRouterHTTP(10 * time.Second)

	for _, h := range inv.Hosts {
		switch h.Connection.Driver {
		case inventory.DriverLocal:
			ex := driver.NewLocalExec()
			execs[h.Name] = ex
			dockers[h.Name] = driver.NewCLIDocker(ex)
		case inventory.DriverSSH:
			ex := driver.NewSSHExec(h.Connection)
			execs[h.Name] = ex
			dockers[h.Name] = driver.NewCLIDocker(ex)
			httpRouter.RegisterHostDialer(h.Name, ex.DialContext)
		default:
			return nil, nil, fmt.Errorf("host %q: unsupported driver %q", h.Name, h.Connection.Driver)
		}
	}

	cleanup := func() {
		for _, ex := range execs {
			_ = ex.Close()
		}
	}

	env := &fault.StaticEnv{
		Execs:      execs,
		Dockers:    dockers,
		HTTPClient: httpRouter,
		Inv:        inv,
		Clk:        clock.Real{},
		PromURL:    promURL,
	}
	return env, cleanup, nil
}
