# Install, launch, replace and uninstall the per-user setup that carries the
# desktop app. Runs on a throwaway windows-latest runner: it writes to the
# current user's %LOCALAPPDATA%, Start menu and HKCU Run key.
param(
  [Parameter(Mandatory = $true)][string]$App,
  [Parameter(Mandatory = $true)][string]$Cli,
  [string]$MakeNsis = 'C:\Program Files (x86)\NSIS\makensis.exe'
)
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -ne 'true') { throw 'This test changes the current user profile; run it only in CI' }

$dir = Join-Path $env:LOCALAPPDATA 'Citadel'
$cliPath = Join-Path $dir 'citadel.exe'
$appPath = Join-Path $dir 'citadel-desktop.exe'
$webData = Join-Path $env:LOCALAPPDATA 'ai.aceteam.citadel\EBWebView'
$menu = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs'
$appLink = Join-Path $menu 'Citadel.lnk'
$browserLink = Join-Path $menu 'Citadel browser setup.lnk'
$runKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$uninstallKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel'
$setup = Join-Path $env:RUNNER_TEMP 'citadel-app-setup.exe'

function Assert($condition, $message) { if (!$condition) { throw $message } }

function Invoke-Setup($path) {
  $process = Start-Process -FilePath $path -ArgumentList '/S' -PassThru
  Assert ($process.WaitForExit(120000)) "$path did not finish"
  return $process.ExitCode
}

# Run the uninstaller in place so its exit code is the real result. Without
# _?= it copies itself to a temporary folder and returns at once.
function Invoke-UninstallInPlace {
  $process = Start-Process -FilePath (Join-Path $dir 'Uninstall.exe') -ArgumentList "/S _?=$dir" -PassThru
  Assert ($process.WaitForExit(120000)) 'the in-place uninstaller did not finish'
  return $process.ExitCode
}

# Open each file the way another program might: reads allowed, writes and
# deletes refused, which is what blocks setup from replacing or removing it.
function Lock-Files([string[]]$Paths) {
  foreach ($path in $Paths) {
    [IO.File]::Open($path, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::Read)
  }
}

function Unlock-Files($Handles) {
  foreach ($handle in $Handles) { $handle.Dispose() }
}

# Size, write time and hash: a replaced or truncated file changes at least one.
function Get-FileState([string[]]$Paths) {
  ($Paths | ForEach-Object {
    $item = Get-Item $_
    "$_ $($item.Length) $($item.LastWriteTimeUtc.Ticks) $((Get-FileHash $_).Hash)"
  }) -join "`n"
}

function Get-Installed($path) {
  @(Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq $path })
}

function Wait-Until($message, [scriptblock]$check) {
  for ($i = 0; $i -lt 60; $i++) {
    if (& $check) { return }
    Start-Sleep -Seconds 1
  }
  Get-CimInstance Win32_Process | Where-Object { $_.Name -match 'citadel|webview' } |
    Format-Table ProcessId, Name, CommandLine -AutoSize | Out-String | Write-Host
  throw $message
}

function Start-App([string[]]$Arguments = @()) {
  # Hosted jobs run as an administrator; model a per-user install owner.
  foreach ($file in $cliPath, $appPath) {
    & icacls.exe $file /setowner (whoami).Trim() | Out-Null
    Assert ($LASTEXITCODE -eq 0) 'could not set CI installer owner'
  }
  $start = @{ FilePath = $appPath; PassThru = $true }
  if ($Arguments.Count) { $start.ArgumentList = $Arguments }
  $process = Start-Process @start
  Wait-Until 'the app did not start its setup child' {
    Assert (!$process.HasExited) "the app exited with $($process.ExitCode)"
    @(Get-Installed $cliPath | Where-Object {
      $_.ParentProcessId -eq $process.Id -and $_.CommandLine -match '--app-hosted' }).Count -eq 1
  }
  Wait-Until 'the app opened no WebView2 window' { Test-Path $webData }
  return $process
}

# The app window by its title. MainWindowHandle is no use here: the
# single-instance plugin keeps a visible helper window of its own.
Add-Type -Namespace CitadelTest -Name User32 -MemberDefinition @'
[DllImport("user32.dll", CharSet = CharSet.Unicode)] public static extern IntPtr FindWindowW(IntPtr cls, string title);
[DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr window);
[DllImport("user32.dll")] public static extern bool PostMessageW(IntPtr window, uint message, IntPtr w, IntPtr l);
'@
function Get-AppWindow {
  $window = [CitadelTest.User32]::FindWindowW([IntPtr]::Zero, 'Citadel')
  Assert ($window -ne [IntPtr]::Zero) 'the app has no window'
  return $window
}
function Test-Window { [CitadelTest.User32]::IsWindowVisible((Get-AppWindow)) }

& $MakeNsis '-V2' "-DOUTPUT_FILE=$setup" "-DSOURCE_EXE=$(Resolve-Path $Cli)" "-DDESKTOP_EXE=$(Resolve-Path $App)" '-DVERSION=0.0.0' 'windows/installer.nsi'
Assert ($LASTEXITCODE -eq 0) 'setup build failed'

# Fresh install.
Assert ((Invoke-Setup $setup) -eq 0) 'setup install failed'
Assert ((Get-FileHash $appPath).Hash -eq (Get-FileHash $App).Hash) 'installed app differs from the CI build'
$shell = New-Object -ComObject WScript.Shell
$link = $shell.CreateShortcut($appLink)
Assert ($link.TargetPath -eq $appPath -and $link.Arguments -eq '') 'Start menu entry does not open the app'
$link = $shell.CreateShortcut($browserLink)
Assert ($link.TargetPath -eq $cliPath -and $link.Arguments -eq 'local setup') 'browser setup entry mismatch'
Assert ((Get-Installed $appPath).Count -eq 0) 'a silent install opened the app'

# Upgrade a foreground worker launched by a scheduled task. The fixture keeps
# the executable image locked without an account, enrollment or network calls.
# Its old worker stop intentionally exits successfully without stopping work.
$fixtureSource = Join-Path $env:RUNNER_TEMP 'setup-worker.go'
$fixtureOld = Join-Path $env:RUNNER_TEMP 'setup-worker-old.exe'
$fixtureNew = Join-Path $env:RUNNER_TEMP 'setup-worker-new.exe'
$fixtureSetup = Join-Path $env:RUNNER_TEMP 'setup-worker-upgrade.exe'
@'
package main
import ("fmt"; "os"; "os/exec"; "time")
var version string
func main() {
  if len(os.Args) > 1 && os.Args[1] == "work" {
    if len(os.Args) > 2 && os.Args[2] == "--background" {
      exe, _ := os.Executable()
      if err := exec.Command(exe, "work").Start(); err != nil { os.Exit(1) }
      return
    }
    for { time.Sleep(time.Second) }
  }
  fmt.Println(version)
}
'@ | Set-Content -LiteralPath $fixtureSource
foreach ($build in @(@($fixtureOld, 'old'), @($fixtureNew, 'new'))) {
  & go build -ldflags "-X main.version=$($build[1])" -o $build[0] $fixtureSource
  Assert ($LASTEXITCODE -eq 0) 'worker fixture build failed'
}
Copy-Item $fixtureOld $cliPath -Force
& $MakeNsis '-V2' "-DOUTPUT_FILE=$fixtureSetup" "-DSOURCE_EXE=$fixtureNew" "-DDESKTOP_EXE=$(Resolve-Path $App)" '-DVERSION=0.0.1' 'windows/installer.nsi'
Assert ($LASTEXITCODE -eq 0) 'upgrade fixture setup build failed'
$taskName = "CitadelSetupUpgrade-$PID"
$idleTaskName = "$taskName-Idle"
$otherDir = Join-Path $env:RUNNER_TEMP 'OtherCitadel'
New-Item -ItemType Directory -Path $otherDir -Force | Out-Null
$otherImage = Join-Path $otherDir 'citadel.exe'
Copy-Item $fixtureOld $otherImage -Force
$otherProcess = Start-Process $otherImage -ArgumentList work -PassThru
try {
  $action = New-ScheduledTaskAction -Execute $cliPath -Argument 'work'
  Register-ScheduledTask -TaskName $taskName -Action $action | Out-Null
  Register-ScheduledTask -TaskName $idleTaskName -Action $action | Out-Null
  Start-ScheduledTask -TaskName $taskName
  Wait-Until 'scheduled worker did not start' { (Get-Installed $cliPath).Count -eq 1 }
  $oldWorker = (Get-Installed $cliPath)[0]
  Assert ((Invoke-Setup $fixtureSetup) -eq 0) 'upgrade over scheduled foreground worker failed'
  Wait-Until 'upgrade did not restart the scheduled worker' {
    @((Get-Installed $cliPath) | Where-Object { $_.CreationDate -gt $oldWorker.CreationDate }).Count -eq 1
  }
  Assert ((Get-ScheduledTask $taskName).State -eq 'Running') 'upgrade did not restart the task'
  Assert ((Get-ScheduledTask $idleTaskName).State -eq 'Ready') 'upgrade started an idle task'
  Assert ((Get-FileHash $cliPath).Hash -eq (Get-FileHash $fixtureNew).Hash) 'worker restarted on the old CLI'
  Assert ((& $cliPath version) -eq 'new') 'installed CLI is not the new version'
  Assert (!$otherProcess.HasExited) 'upgrade killed another installation'
} finally {
  foreach ($name in $taskName, $idleTaskName) {
    Stop-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $name -Confirm:$false -ErrorAction SilentlyContinue
  }
  Get-Installed $cliPath | ForEach-Object { Stop-Process -Id $_.ProcessId -Force }
  $otherProcess.Kill()
  $otherProcess.WaitForExit()
}
# Without a scheduled task, restore a previously running worker in background.
$foreground = Start-Process $cliPath -ArgumentList work -PassThru
Wait-Until 'foreground fixture did not start' { (Get-Installed $cliPath).Count -eq 1 }
Assert ((Invoke-Setup $fixtureSetup) -eq 0) 'upgrade over foreground worker failed'
Wait-Until 'upgrade did not restart the foreground worker' {
  @((Get-Installed $cliPath) | Where-Object { $_.ProcessId -ne $foreground.Id }).Count -eq 1
}
Get-Installed $cliPath | ForEach-Object { Stop-Process -Id $_.ProcessId -Force }
Wait-Until 'fixture worker did not exit' { (Get-Installed $cliPath).Count -eq 0 }
Assert ((Invoke-Setup $setup) -eq 0) 'restore real CLI after worker upgrade smoke failed'

# Setup over binaries another process holds open fails, says so, and leaves
# them as they were. Each holds its file through the 20 second wait.
$binaries = @($cliPath, $appPath)
$before = Get-FileState $binaries
$locks = Lock-Files $binaries
try {
  $diagnostic = & "$env:SystemRoot\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File windows/upgrade.ps1 Diagnose $cliPath
  Assert ($LASTEXITCODE -eq 0 -and ($diagnostic -join ' ') -match "PID $PID") 'locked-file diagnostic did not name the locking process'
  $code = Invoke-Setup $setup
} finally {
  Unlock-Files $locks
}
Assert ($code -ne 0) 'setup reported success over locked binaries'
Assert ((Get-FileState $binaries) -eq $before) 'a failed setup changed the installed binaries'
# The same setup succeeds once the handles are closed.
Assert ((Invoke-Setup $setup) -eq 0) 'setup failed after the binaries were released'
Assert ((Get-FileHash $cliPath).Hash -eq (Get-FileHash $Cli).Hash) 'retried setup did not install the CLI'
Assert ((Get-FileHash $appPath).Hash -eq (Get-FileHash $App).Hash) 'retried setup did not install the app'

# Uninstalling locked binaries fails and does not claim removal: the binaries,
# the uninstaller and its Apps entry all stay.
$before = Get-FileState $binaries
$locks = Lock-Files $binaries
try {
  $code = Invoke-UninstallInPlace
} finally {
  Unlock-Files $locks
}
Assert ($code -ne 0) 'uninstall reported success over locked binaries'
Assert ((Get-FileState $binaries) -eq $before) 'a failed uninstall changed the installed binaries'
Assert (Test-Path $uninstallKey) 'a failed uninstall removed the Apps entry'
Assert (Test-Path (Join-Path $dir 'Uninstall.exe')) 'a failed uninstall removed the uninstaller'
# The same uninstall succeeds once the handles are closed.
Assert ((Invoke-UninstallInPlace) -eq 0) 'uninstall failed after the binaries were released'
Assert (!(Test-Path $uninstallKey)) 'retried uninstall left the Apps entry'
foreach ($path in $binaries) { Assert (!(Test-Path $path)) "retried uninstall left $path" }
# An in-place uninstaller cannot delete itself; reinstall for the steps below.
Remove-Item (Join-Path $dir 'Uninstall.exe')
Assert ((Invoke-Setup $setup) -eq 0) 'reinstall after the locked binary checks failed'

# A quit request with no running app opens nothing and returns.
$quit = Start-Process -FilePath $appPath -ArgumentList '--quit' -PassThru
Assert ($quit.WaitForExit(30000) -and $quit.ExitCode -eq 0) 'quit request without a running app failed'
Assert (!(Test-Path $webData)) 'quit request opened a window'

# The state the tray polls, on a PC with no AceTeam account.
$state = & $cliPath worker state | ConvertFrom-Json
Assert ($LASTEXITCODE -eq 0) 'worker state failed'
Assert (!$state.enrolled -and !$state.worker.running -and !$state.can_resume -and !$state.machine_service) "unexpected worker state: $($state | ConvertTo-Json -Compress)"

# A sign-in start stays in the tray until a second launch opens the window.
$running = Start-App -Arguments '--hidden'
Assert (!(Test-Window)) 'a sign-in start opened a window'
Start-Process -FilePath $appPath -ArgumentList '--hidden' -Wait
Assert (!(Test-Window)) 'a second sign-in start opened the window'
Start-Process -FilePath $appPath -Wait
Wait-Until 'a second launch did not open the window' { Test-Window }

# Closing the window keeps the app and its setup child running in the tray.
$wmClose = 0x10
Assert ([CitadelTest.User32]::PostMessageW((Get-AppWindow), $wmClose, [IntPtr]::Zero, [IntPtr]::Zero)) 'the window did not take a close request'
Wait-Until 'closing did not hide the window' { !(Test-Window) }
Start-Sleep -Seconds 3
Assert (!$running.HasExited) 'closing the window ended the app'
Assert (@(Get-Installed $cliPath | Where-Object { $_.CommandLine -match '--app-hosted' }).Count -eq 1) 'closing the window stopped local setup'

# Installing over a running app closes it and its setup child.
Assert ((Invoke-Setup $setup) -eq 0) 'setup over the running app failed'
Assert ($running.HasExited -and $running.ExitCode -eq 0) 'setup did not close the app cleanly'
Assert ((Get-Installed $cliPath).Count -eq 0) 'setup left the setup child running'

# Uninstalling with the app running removes it and keeps user data.
$running = Start-App
$data = Join-Path $dir 'user-data-marker'
Set-Content $data 'keep'
New-ItemProperty $runKey -Name 'CitadelDesktop' -Value "`"$appPath`" --hidden" -PropertyType String -Force | Out-Null
# The uninstaller runs from a temporary copy, so wait for its last step.
Invoke-Setup (Join-Path $dir 'Uninstall.exe') | Out-Null
Wait-Until 'uninstall did not finish' { !(Test-Path $uninstallKey) }
Assert ($running.HasExited -and $running.ExitCode -eq 0) 'uninstall did not close the app cleanly'
foreach ($path in $appPath, $cliPath, $appLink, $browserLink, $webData) {
  Assert (!(Test-Path $path)) "uninstall left $path"
}
Assert (!(Get-ItemProperty $runKey 'CitadelDesktop' -ErrorAction SilentlyContinue)) 'uninstall left the app Run value'
Assert (Test-Path $data) 'uninstall removed user data'
Remove-Item $data

# A Run value that starts another copy of the app is not ours to remove.
Assert ((Invoke-Setup $setup) -eq 0) 'second install failed'
$other = '"C:\OtherCitadel\citadel-desktop.exe" --hidden'
New-ItemProperty $runKey -Name 'CitadelDesktop' -Value $other -PropertyType String -Force | Out-Null
Invoke-Setup (Join-Path $dir 'Uninstall.exe') | Out-Null
Wait-Until 'second uninstall did not finish' { !(Test-Path $uninstallKey) }
Assert ((Get-ItemPropertyValue $runKey 'CitadelDesktop') -eq $other) 'uninstall removed another app Run value'
Remove-ItemProperty $runKey 'CitadelDesktop'

# Uninstall removes a worker Run value that starts this installation's
# citadel.exe, whatever its arguments, and keeps one for any other path.
function Test-WorkerRunValue([string]$Value, [bool]$Owned) {
  Assert ((Invoke-Setup $setup) -eq 0) "install for worker Run value failed: $Value"
  New-ItemProperty $runKey -Name 'CitadelWorker' -Value $Value -PropertyType String -Force | Out-Null
  Invoke-Setup (Join-Path $dir 'Uninstall.exe') | Out-Null
  Wait-Until "uninstall did not finish for worker Run value: $Value" { !(Test-Path $uninstallKey) }
  $left = Get-ItemProperty $runKey 'CitadelWorker' -ErrorAction SilentlyContinue
  if ($Owned) {
    Assert (!$left) "uninstall left this installation's worker Run value: $Value"
  } else {
    Assert ($left -and (Get-ItemPropertyValue $runKey 'CitadelWorker') -eq $Value) "uninstall removed another installation's worker Run value: $Value"
    Remove-ItemProperty $runKey 'CitadelWorker'
  }
}
$tab = "`t"
foreach ($value in @(
    "`"$cliPath`" work --background",
    "`"$cliPath`" work",
    "`"$cliPath`"",
    "  `"$($cliPath.ToUpperInvariant())`"$($tab)work --background",
    "`"$($cliPath.Replace('\', '/'))`" work --background",
    "$cliPath work --background")) {
  Test-WorkerRunValue $value $true
}
foreach ($value in @(
    '"C:\OtherCitadel\citadel.exe" work --background',
    "`"$($dir)-Other\citadel.exe`" work --background",
    "`"$($cliPath).old`" work --background",
    "`"$($cliPath)`"x work --background",
    "$($cliPath)x work --background",
    "`"$cliPath work --background")) {
  Test-WorkerRunValue $value $false
}
Write-Host 'Desktop app setup: installed, launched, closed on request and removed.'
