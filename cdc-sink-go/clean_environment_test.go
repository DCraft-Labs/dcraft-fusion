package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The test program is the process that hides its secrets: see TestMain.
func TestTheEnvironmentHoldsNoSecrets(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-an-argument")
	cmd.Env = []string{"HIDE_TEST=1", "WORKER_SHARED_SECRET=" + canary, "REDIS_URL=redis://:" + canary + "@x/0", "SINK_GROUP=g"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatal(err, strings.ReplaceAll(string(out), canary, "SECRET"))
	}
	if got := strings.TrimSpace(string(out)); got != "secret=true url=true group=g args=2 pipe=false shown=false" {
		t.Error(strings.ReplaceAll(got, canary, "SECRET"))
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("HIDE_TEST") == "" {
		os.Exit(m.Run())
	}
	if err := hideSecrets(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	_, pipe := os.LookupEnv(secretsPipe)
	shown, _ := os.ReadFile("/proc/self/environ") // Linux only
	fmt.Printf("secret=%t url=%t group=%s args=%d pipe=%t shown=%t\n", os.Getenv("WORKER_SHARED_SECRET") == canary, strings.Contains(os.Getenv("REDIS_URL"), canary),
		os.Getenv("SINK_GROUP"), len(os.Args), pipe, strings.Contains(string(shown), canary))
}
