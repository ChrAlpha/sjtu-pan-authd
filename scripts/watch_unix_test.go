//go:build !windows

package scripts

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLaunchAgent(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "bin & tools")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rclone", "sjtu-pan-authd"} {
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(home, "sample <test>.toml")
	if err := os.WriteFile(config, nil, 0600); err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("watch.sh")
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		driver := `launchctl() { echo "$1" >> "$HOME/events"; }; . "$0"`
		cmd := exec.CommandContext(t.Context(), "/bin/sh", append([]string{"-c", driver, script}, args...)...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("watch %v: %v %s", args, err, out)
		}
	}
	run("install", filepath.Base(config))
	plist := filepath.Join(home, "Library", "LaunchAgents", "io.github.ChrAlpha.sjtu-pan-authd.watch.plist")
	data, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	var job struct {
		Args []string `xml:"dict>array>string"`
		Path string   `xml:"dict>dict>string"`
	}
	if err := xml.Unmarshal(data, &job); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(job.Args, []string{filepath.Join(bin, "sjtu-pan-authd"), "watch", "--config", config}) || !strings.HasPrefix(job.Path, bin+":") {
		t.Fatalf("wrong launch arguments: %+v", job)
	}
	run("pause")
	run("resume")
	run("uninstall")
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Error("agent left behind")
	}
	data, err = os.ReadFile(filepath.Join(home, "events"))
	if err != nil || strings.Join(strings.Fields(string(data)), " ") != "enable bootstrap disable print bootout enable bootstrap print bootout" {
		t.Fatalf("unexpected launchctl calls: %q, %v", data, err)
	}
}
