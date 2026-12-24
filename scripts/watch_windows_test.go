package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLoginTask(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"sjtu-pan-authd.exe", "sjtu-pan-watch.exe", "rclone.exe", "test [1]'s & sample.toml"} {
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Use the native ScheduledTasks constructors for validation. Substitute
	// every command that would otherwise contact the task scheduler.
	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NonInteractive", "-NoProfile", "-Command", `
$ErrorActionPreference='Stop'
Import-Module ScheduledTasks
$events = [Collections.Generic.List[string]]::new()
$bin = ($env:Path -split ';')[0]
$config = Join-Path $bin "test [1]'s & sample.toml"
function Register-ScheduledTask($TaskName,$Action,$Trigger,$Principal,$Settings) {
    if ($Action.Execute -ne (Join-Path $bin 'sjtu-pan-watch.exe')) { throw 'expected GUI executable' }
    if ($Action.Arguments -ne ('watch --config "{0}"' -f $config)) { throw 'expected literal config argument' }
    if ($Principal.LogonType -ne 'Interactive' -or $Principal.RunLevel -ne 'Limited') { throw 'unexpected principal' }
    if ($Settings.ExecutionTimeLimit -ne 'PT0S' -or $Settings.MultipleInstances -ne 'IgnoreNew' -or $Settings.DisallowStartIfOnBatteries -or $Settings.StopIfGoingOnBatteries) { throw 'unexpected settings' }
    $events.Add('register')
}
function Start-ScheduledTask { $events.Add('start') }
function Stop-ScheduledTask { $events.Add('stop') }
function Enable-ScheduledTask { $events.Add('enable') }
function Disable-ScheduledTask { $events.Add('disable') }
function Unregister-ScheduledTask { $events.Add('unregister') }
$installer = [scriptblock]::Create((Get-Content -Raw -LiteralPath ./watch.ps1))
& $installer install $config
& $installer pause
& $installer resume
& $installer uninstall
if (($events -join ' ') -ne 'register start disable stop enable start disable stop unregister') { throw 'unexpected action sequence' }
`)
	cmd.Env = append(os.Environ(), "Path="+bin+";"+os.Getenv("Path"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("watch.ps1: %v %s", err, out)
	}
}
