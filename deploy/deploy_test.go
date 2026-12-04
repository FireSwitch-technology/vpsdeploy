package deploy

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/FireSwitch-technology/vpsdeploy/config"
)

func TestSplitLeadingEnvVars(t *testing.T) {
	cmd := `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o ./bin/myapp ./cmd/api`
	env, rest := splitLeadingEnvVars(cmd)

	wantEnv := []string{"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("env = %v, want %v", env, wantEnv)
	}
	if rest != "go build -o ./bin/myapp ./cmd/api" {
		t.Errorf("rest = %q", rest)
	}
}

func TestSelectServices(t *testing.T) {
	target := &config.Target{
		Name: "production",
		Services: map[string]*config.Service{
			"api":    {Name: "api", Unit: "myapp-api"},
			"worker": {Name: "worker", Unit: "myapp-worker"},
		},
	}

	all, err := selectServices(target, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("selectServices all = (%v, %v)", all, err)
	}

	byUnit, err := selectServices(target, "myapp-worker")
	if err != nil || len(byUnit) != 1 || byUnit[0].Name != "worker" {
		t.Fatalf("selectServices by unit = (%v, %v)", byUnit, err)
	}

	if _, err := selectServices(target, "unknown"); err == nil {
		t.Fatal("expected error for unknown service")
	}
}

func TestEscapeModulePath(t *testing.T) {
	got := escapeModulePath("github.com/FireSwitch-technology/vpsdeploy")
	want := "github.com/!fire!switch-technology/vpsdeploy"
	if got != want {
		t.Errorf("escapeModulePath = %q, want %q", got, want)
	}
}

func TestResolveLinuxVPSDeployBinary_FromUnrelatedDir(t *testing.T) {
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	// Simulate running `vpsdeploy deploy` from another project directory.
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	binPath, cleanup, err := resolveLinuxVPSDeployBinary(context.Background(), &config.Target{})
	if err != nil {
		t.Fatalf("resolveLinuxVPSDeployBinary failed from unrelated dir: %v", err)
	}
	if cleanup {
		defer os.Remove(binPath)
	}

	data, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read resolved binary: %v", err)
	}
	if !bytes.HasPrefix(data, []byte{0x7f, 'E', 'L', 'F'}) {
		t.Fatalf("expected Linux ELF binary, got header %x", data[:min(4, len(data))])
	}
}
