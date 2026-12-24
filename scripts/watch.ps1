[CmdletBinding()]
param(
    [Parameter(Mandatory, Position = 0)]
    [ValidateSet('install', 'pause', 'resume', 'uninstall')]
    [string] $Action,
    [Parameter(Position = 1)]
    [string] $Config
)
$ErrorActionPreference = 'Stop'
$user = [Security.Principal.WindowsIdentity]::GetCurrent()
$name = 'SJTU Pan Watch ' + $user.User.Value

if ($Action -eq 'install') {
    if (!$Config -or !(Test-Path -LiteralPath $Config -PathType Leaf)) {
        throw 'Usage: .\watch.ps1 install <config.toml>'
    }
    $file = (Get-Item -LiteralPath $Config).FullName
    $cli = Get-Command sjtu-pan-authd.exe -CommandType Application | Select-Object -First 1
    $bin = Split-Path -LiteralPath $cli.Path
    $client = (Get-Item -LiteralPath (Join-Path $bin 'sjtu-pan-watch.exe')).FullName
    Get-Command rclone.exe -CommandType Application | Out-Null

    # Run the client directly so Task Scheduler also stops it on pause.
    $job = New-ScheduledTaskAction -Execute $client -Argument ('watch --config "{0}"' -f $file)
    $trigger = New-ScheduledTaskTrigger -AtLogOn -User $user.Name
    $principal = New-ScheduledTaskPrincipal -UserId $user.Name -LogonType Interactive -RunLevel Limited
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew `
        -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    Register-ScheduledTask -TaskName $name -Action $job -Trigger $trigger -Principal $principal -Settings $settings | Out-Null
    Start-ScheduledTask -TaskName $name
} elseif ($Action -eq 'resume') {
    Enable-ScheduledTask -TaskName $name | Out-Null
    Start-ScheduledTask -TaskName $name
} else {
    Disable-ScheduledTask -TaskName $name | Out-Null
    Stop-ScheduledTask -TaskName $name
    if ($Action -eq 'uninstall') {
        Unregister-ScheduledTask -TaskName $name -Confirm:$false
    }
}
