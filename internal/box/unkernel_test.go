package box

import (
	"errors"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/vm"
)

// unkernel boots its own distributions: with nothing configured the lockfile's language image must
// not be asked for, and an image, a build or a port it cannot do is refused by name, which a recreate
// asks before it deletes the sandbox that works.
func TestUnkernelTakesItsOwnImageAndRefusesTheRest(t *testing.T) {
	fresh := func() *Env {
		e := prepEnvFor(t, "", nil, map[string]string{"package-lock.json": "{}"})
		e.VM, e.Cfg.Backend = vm.NewUnkernel(), "unkernel"
		return e
	}
	e := fresh()
	if image, _ := e.Image(); image != "alpine" {
		t.Errorf("image %q, want alpine", image)
	}
	if err := e.refusal(); err != nil {
		t.Errorf("the defaults are refused: %v", err)
	}
	for name, set := range map[string]func(*config.Config){
		"node:24":     func(c *config.Config) { c.Image = "node:24" },
		"udp":         func(c *config.Config) { c.Network.Ports = []string{"5000:5000/udp"} },
		"8192 MiB":    func(c *config.Config) { c.Memory = "8G" },
		"Smolfile":    func(c *config.Config) { c.Smolfile = "Smolfile" },
		"boot the im": func(c *config.Config) { c.Build = "Dockerfile" },
	} {
		e := fresh()
		set(&e.Cfg)
		err := e.refusal()
		var be *Error
		if !errors.As(err, &be) || be.Cause != "UNSUPPORTED" || !strings.Contains(strings.ToLower(be.Reason), strings.ToLower(name)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s := Instructions(config.Config{Backend: "unkernel"}); strings.Contains(s, "microVM") {
		t.Error("the brief calls it a microVM")
	}
}
