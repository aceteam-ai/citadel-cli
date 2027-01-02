param([Parameter(Mandatory = $true)][string]$Work)
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/upgrade.ps1"
function Assert($condition, $message) { if (!$condition) { throw $message } }
$Image = 'C:\Users\Test User\AppData\Local\Citadel\citadel.exe'
$StateFile = Join-Path $Work 'upgrade-state.json'
$script:events = @()
$script:processes = @()
function Get-CimInstance($ClassName, $Filter) {
  if ($Filter -match '^ProcessId = (\d+)$') {
    $script:processes | Where-Object { $_.ProcessId -eq [int]$Matches[1] }
  } else { $script:processes }
}
function Invoke-CimMethod($InputObject, $MethodName, $Arguments) {
  $script:events += "kill:$($InputObject.ProcessId)"
  $script:processes = @($script:processes | Where-Object { $_.ProcessId -ne $InputObject.ProcessId })
  @{ ReturnValue = 0 }
}
function Invoke-WorkerStop($Image) { $script:events += 'worker stop' }
function Start-Process($FilePath, $ArgumentList, $WindowStyle, [switch]$PassThru) {
  $script:events += "start:$ArgumentList"
  $result = [pscustomobject]@{ ExitCode = 0 }
  $result | Add-Member ScriptMethod WaitForExit { param($timeout) return $true }
  $result
}
function New-Task($Path, $Executable, $State, $Enabled) {
  $task = [pscustomobject]@{
    Path = $Path; State = $State; Enabled = $Enabled
    Definition = @{ Actions = @(@{ Type = 0; Path = $Executable }) }
  }
  $task | Add-Member ScriptMethod Stop { param($flags) $script:events += "stop:$($this.Path)"; $this.State = 3 }
  $task | Add-Member ScriptMethod Run { param($args) $script:events += "run:$($this.Path)"; $this.State = 4 }
  $task
}
$script:tasks = @(
  (New-Task '\Worker' $Image.ToUpperInvariant() 4 $true),
  (New-Task '\Idle' $Image 3 $true),
  (New-Task '\Disabled' $Image 1 $false),
  (New-Task '\Other' "$Image.old" 4 $true)
)
$folder = [pscustomobject]@{}
$folder | Add-Member ScriptMethod GetTasks { param($flags) $script:tasks }
$folder | Add-Member ScriptMethod GetFolders { param($flags) @() }
$folder | Add-Member ScriptMethod GetTask { param($path) $script:tasks | Where-Object { $_.Path -eq $path } }
$scheduler = [pscustomobject]@{ Folder = $folder }
$scheduler | Add-Member ScriptMethod GetFolder { param($path) $this.Folder }
$script:processes = @(
  [pscustomobject]@{ ProcessId = 11; ExecutablePath = $Image; CommandLine = "`"$Image`" work" },
  [pscustomobject]@{ ProcessId = 12; ExecutablePath = "$Image.old"; CommandLine = 'other work' }
)
Stop-InstallImage $Image $StateFile $scheduler
Assert (($script:events -join ',') -eq 'worker stop,stop:\Worker,stop:\Idle,stop:\Disabled,kill:11') 'shutdown order or image scope changed'
Assert ($script:processes.Count -eq 1 -and $script:processes[0].ProcessId -eq 12) 'another image was killed'
Assert (!$script:tasks[0].Enabled -and !$script:tasks[1].Enabled -and $script:tasks[3].Enabled) 'task scope changed'
Resume-InstallImage $Image $StateFile $scheduler
Assert ($script:events[-1] -eq 'run:\Worker') 'running task was not restored, or an idle task/duplicate worker started'
Assert ($script:tasks[0].Enabled -and $script:tasks[1].Enabled -and !$script:tasks[2].Enabled) 'task enabled states were not restored'
Assert (!(Test-Path $StateFile)) 'resume left stale state'
# No worker before setup means none is started; a foreground worker is resumed.
$script:tasks = @()
foreach ($running in @($false, $true)) {
  $script:events = @()
  $script:processes = @()
  if ($running) { $script:processes = @([pscustomobject]@{ ProcessId = 20; ExecutablePath = $Image; CommandLine = "`"$Image`" work" }) }
  Stop-InstallImage $Image $StateFile $scheduler
  Resume-InstallImage $Image $StateFile $scheduler
  Assert (($script:events -contains 'start:work --background') -eq $running) 'worker running state was not restored'
}
# If shutdown fails before the task or worker exits, restoration must not
# start duplicate instances. This also models a second Resume after a failure.
$script:tasks = @((New-Task '\Worker' $Image 4 $true))
@{ Tasks = @(@{ Path = '\Worker'; Enabled = $true; Running = $true }); Worker = $true } |
  ConvertTo-Json -Depth 5 | Set-Content $StateFile
$script:events = @()
Resume-InstallImage $Image $StateFile $scheduler
Assert ($script:events.Count -eq 0) 'failure recovery duplicated a running task'
@{ Tasks = @(); Worker = $true } | ConvertTo-Json | Set-Content $StateFile
$script:processes = @([pscustomobject]@{ ProcessId = 30; ExecutablePath = $Image; CommandLine = "`"$Image`" work" })
Resume-InstallImage $Image $StateFile $scheduler
Assert ($script:events.Count -eq 0) 'failure recovery duplicated a running worker'
Write-Output 'Upgrade helper state and path scope passed.'
