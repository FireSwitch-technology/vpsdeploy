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

func TestBuildRemoteMigrateCommand(t *testing.T) {
	target := &config.Target{
		WorkingDir:    "/opt/valsign/dev",
		RemoteEnvPath: "/opt/valsign/dev/.env.development",
	}

	v1 := 1
	cmdForce := buildRemoteMigrateCommand("root", target, "/opt/valsign/dev/bin/vpsdeploy", "/opt/valsign/dev/migrations", "force", RemoteMigrateOptions{
		ForceVersion: &v1,
	})
	wantForce := "cd '/opt/valsign/dev' && '/opt/valsign/dev/bin/vpsdeploy' migrate force 1 --env '/opt/valsign/dev/.env.development'"
	if cmdForce != wantForce {
		t.Errorf("cmdForce =\n  %q\nwant:\n  %q", cmdForce, wantForce)
	}

	vNeg := -1
	cmdReset := buildRemoteMigrateCommand("root", target, "/opt/valsign/dev/bin/vpsdeploy", "/opt/valsign/dev/migrations", "force", RemoteMigrateOptions{
		ForceVersion: &vNeg,
	})
	wantReset := "cd '/opt/valsign/dev' && '/opt/valsign/dev/bin/vpsdeploy' migrate force -1 --env '/opt/valsign/dev/.env.development'"
	if cmdReset != wantReset {
		t.Errorf("cmdReset =\n  %q\nwant:\n  %q", cmdReset, wantReset)
	}

	cmdUp := buildRemoteMigrateCommand("deploy", target, "/opt/valsign/dev/bin/vpsdeploy", "/opt/valsign/dev/migrations", "up", RemoteMigrateOptions{
		Steps: 2,
	})
	if !bytes.Contains([]byte(cmdUp), []byte("migrate up --dir")) || !bytes.Contains([]byte(cmdUp), []byte("--steps 2")) || !bytes.Contains([]byte(cmdUp), []byte("sudo sh -c")) {
		t.Errorf("unexpected cmdUp: %q", cmdUp)
	}
}
