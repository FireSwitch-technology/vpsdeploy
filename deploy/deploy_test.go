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

func TestBuildOrphanCleanupCommandAndParse(t *testing.T) {
	rootCmd := buildOrphanCleanupCommand("root", "/opt/valsign/dev/bin/api-dev")
	if !bytes.HasPrefix([]byte(rootCmd), []byte("sh -c ")) {
		t.Errorf("expected sh -c for root, got %q", rootCmd)
	}
	if !bytes.Contains([]byte(rootCmd), []byte("/opt/valsign/dev/bin/api-dev")) || !bytes.Contains([]byte(rootCmd), []byte("(deleted)")) {
		t.Errorf("expected binary path and (deleted) match in cleanup command: %q", rootCmd)
	}

	sudoCmd := buildOrphanCleanupCommand("deploy", "/opt/valsign/dev/bin/api-dev")
	if !bytes.HasPrefix([]byte(sudoCmd), []byte("sudo sh -c ")) {
		t.Errorf("expected sudo sh -c for non-root, got %q", sudoCmd)
	}

	if got := parseOrphanCleanupOutput("orphans: 1234 5678\n"); got != "1234 5678" {
		t.Errorf("parseOrphanCleanupOutput = %q, want %q", got, "1234 5678")
	}
	if got := parseOrphanCleanupOutput(""); got != "" {
		t.Errorf("parseOrphanCleanupOutput empty = %q, want empty", got)
	}
}

func TestParseSystemdShowAndValidateServiceHealth(t *testing.T) {
	healthyRaw := "ActiveState=active\nSubState=running\nMainPID=4242\nNRestarts=0\n"
	props := parseSystemdShow(healthyRaw)
	if props["MainPID"] != "4242" {
		t.Fatalf("MainPID = %q, want 4242", props["MainPID"])
	}
	if err := validateServiceHealth("api", "myapp-api", props); err != nil {
		t.Fatalf("expected healthy service to pass, got %v", err)
	}

	crashLoop := parseSystemdShow("ActiveState=activating\nSubState=auto-restart\nMainPID=0\nNRestarts=1\n")
	if err := validateServiceHealth("api", "myapp-api", crashLoop); err == nil {
		t.Fatal("expected crash-looping service to fail validation")
	}

	restarted := parseSystemdShow("ActiveState=active\nSubState=running\nMainPID=9999\nNRestarts=2\n")
	if err := validateServiceHealth("api", "myapp-api", restarted); err == nil {
		t.Fatal("expected service with NRestarts>0 to fail validation")
	}

	failed := parseSystemdShow("ActiveState=failed\nSubState=failed\nMainPID=0\nNRestarts=0\n")
	if err := validateServiceHealth("api", "myapp-api", failed); err == nil {
		t.Fatal("expected failed service to fail validation")
	}
}

func TestServiceBinaryPath(t *testing.T) {
	target := &config.Target{RemoteBinDir: "/opt/myapp/bin"}

	uploaded := &config.Service{
		LocalArtifact: "./bin/api-dev",
		ExecStart:     "/opt/myapp/bin/api-dev --port=8080",
	}
	if got := serviceBinaryPath(target, uploaded); got != "/opt/myapp/bin/api-dev" {
		t.Errorf("uploaded serviceBinaryPath = %q", got)
	}

	uploadFalse := false
	runtimeSvc := &config.Service{
		Upload:    &uploadFalse,
		ExecStart: "/usr/bin/node /opt/myapp/dist/server.js",
	}
	if got := serviceBinaryPath(target, runtimeSvc); got != "/usr/bin/node" {
		t.Errorf("runtime serviceBinaryPath = %q", got)
	}
}

func TestBuildServiceCheckCommand(t *testing.T) {
	cmd := buildServiceCheckCommand("root", "myapp-api", "/opt/myapp/bin/api", "/opt/myapp/.env", true)
	if !bytes.HasPrefix([]byte(cmd), []byte("sh -c ")) {
		t.Errorf("expected sh -c for root, got %q", cmd)
	}
	if !bytes.Contains([]byte(cmd), []byte("CHECK_ORPHANS=1")) || !bytes.Contains([]byte(cmd), []byte("/opt/myapp/bin/api")) {
		t.Errorf("unexpected check command: %q", cmd)
	}

	sudoCmd := buildServiceCheckCommand("deploy", "myapp-web", "/usr/bin/node", "/opt/myapp/.env", false)
	if !bytes.HasPrefix([]byte(sudoCmd), []byte("sudo sh -c ")) || !bytes.Contains([]byte(sudoCmd), []byte("CHECK_ORPHANS=0")) {
		t.Errorf("unexpected non-root check command: %q", sudoCmd)
	}
}

func TestEvaluateServiceCheck(t *testing.T) {
	healthyProps := parseSystemdShow(
		"LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=2712\nNRestarts=1\n" +
			"ActiveEnterTimestamp=Wed 2026-12-02 17:59:47 CET\nUnitFileFound=true\nEnvFileFound=true\n" +
			"BinaryFound=true\nMainExe=/opt/myapp/bin/api\nOrphanPIDs=\n",
	)
	st := evaluateServiceCheck("api", "myapp-api", "/opt/myapp/bin/api", true, healthyProps)
	if !st.Healthy || len(st.Issues) != 0 || st.NRestarts != 1 {
		t.Fatalf("expected healthy service, got %+v", st)
	}

	unhealthyProps := parseSystemdShow(
		"LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nNRestarts=0\n" +
			"UnitFileFound=false\nEnvFileFound=false\nBinaryFound=false\n",
	)
	bad := evaluateServiceCheck("worker", "myapp-worker", "/opt/myapp/bin/worker", true, unhealthyProps)
	if bad.Healthy {
		t.Fatalf("expected unhealthy service, got %+v", bad)
	}
	for _, wantIssue := range []string{"unit=missing", "binary=missing", "env=missing", "state=inactive/dead"} {
		found := false
		for _, got := range bad.Issues {
			if got == wantIssue {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected issue %q in %v", wantIssue, bad.Issues)
		}
	}

	staleProps := parseSystemdShow(
		"LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=100\nNRestarts=0\n" +
			"UnitFileFound=true\nEnvFileFound=true\nBinaryFound=true\n" +
			"MainExe=/opt/myapp/bin/api (deleted)\nOrphanPIDs=200,300\n",
	)
	stale := evaluateServiceCheck("api", "myapp-api", "/opt/myapp/bin/api", true, staleProps)
	if stale.Healthy || !stale.StaleBinary || !reflect.DeepEqual(stale.OrphanPIDs, []string{"200", "300"}) {
		t.Fatalf("expected stale binary + orphans to fail check, got %+v", stale)
	}
}
