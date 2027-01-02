# Per-user setup transaction. Only touch tasks and processes for this image.
param(
  [ValidateSet('Stop', 'Resume', 'Diagnose')][string]$Phase,
  [string]$Image,
  [string]$StateFile
)
$ErrorActionPreference = 'Stop'

function Get-ImageProcesses([string]$Image) {
  @(Get-CimInstance Win32_Process -Filter "Name = 'citadel.exe'" |
    Where-Object { $_.ExecutablePath -and $_.ExecutablePath -eq $Image })
}

function Get-ImageTasks($Folder, [string]$Image) {
  foreach ($task in $Folder.GetTasks(1)) {
    foreach ($action in $task.Definition.Actions) {
      if ($action.Type -eq 0 -and
          [Environment]::ExpandEnvironmentVariables($action.Path).Trim('"').Replace('/', '\') -eq $Image.Replace('/', '\')) {
        $task
        break
      }
    }
  }
  foreach ($child in $Folder.GetFolders(0)) { Get-ImageTasks $child $Image }
}

# Restart Manager identifies applications holding the file even if their image
# is not citadel.exe (for example an editor or a scanner).
function Get-ImageLockOwners([string]$Image) {
  Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class CitadelFileOwners {
  [StructLayout(LayoutKind.Sequential)] public struct UniqueProcess {
    public uint Id; public System.Runtime.InteropServices.ComTypes.FILETIME Start;
  }
  [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)] public struct Info {
    public UniqueProcess Process;
    [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 256)] public string Name;
    [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 64)] public string Service;
    public uint Type, Status, Session;
    [MarshalAs(UnmanagedType.Bool)] public bool Restartable;
  }
  [DllImport("rstrtmgr.dll", CharSet = CharSet.Unicode)] static extern int RmStartSession(out uint handle, int flags, System.Text.StringBuilder key);
  [DllImport("rstrtmgr.dll", CharSet = CharSet.Unicode)] static extern int RmRegisterResources(uint handle, uint files, string[] names, uint apps, IntPtr processes, uint services, IntPtr serviceNames);
  [DllImport("rstrtmgr.dll")] static extern int RmGetList(uint handle, out uint needed, ref uint count, [In, Out] Info[] info, ref uint reason);
  [DllImport("rstrtmgr.dll")] static extern int RmEndSession(uint handle);
  public static Info[] Get(string path) {
    uint handle;
    int error = RmStartSession(out handle, 0, new System.Text.StringBuilder(33));
    if (error != 0) throw new System.ComponentModel.Win32Exception(error);
    try {
      error = RmRegisterResources(handle, 1, new[] {path}, 0, IntPtr.Zero, 0, IntPtr.Zero);
      if (error != 0) throw new System.ComponentModel.Win32Exception(error);
      for (int i = 0; i < 5; i++) {
        uint needed, count = 0, reason = 0;
        error = RmGetList(handle, out needed, ref count, null, ref reason);
        if (error == 0) return new Info[0];
        if (error != 234) throw new System.ComponentModel.Win32Exception(error);
        var info = new Info[needed]; count = needed;
        error = RmGetList(handle, out needed, ref count, info, ref reason);
        if (error == 234) continue;
        if (error != 0) throw new System.ComponentModel.Win32Exception(error);
        Array.Resize(ref info, (int)count); return info;
      }
      throw new Exception("File owners changed during inspection");
    } finally { RmEndSession(handle); }
  }
}
'@
  $owners = @([CitadelFileOwners]::Get($Image) | ForEach-Object { "$($_.Name) (PID $($_.Process.Id))" })
  if ($owners.Count) { return "citadel.exe is in use by $($owners -join ', '). Close these applications and retry setup." }
  return 'citadel.exe cannot be written. Check file permissions and close applications using Citadel, then retry setup.'
}

function Invoke-WorkerStop([string]$Image) {
  # An old worker stop may hang or not know about foreground workers.
  $process = Start-Process -FilePath $Image -ArgumentList 'worker stop' -WindowStyle Hidden -PassThru
  if (!$process.WaitForExit(10000)) {
    $process.Kill()
    if (!$process.WaitForExit(5000)) { throw 'worker stop did not exit within 15 seconds' }
  }
}

function Stop-InstallImage([string]$Image, [string]$StateFile, $Scheduler) {
  $processes = @(Get-ImageProcesses $Image)
  $tasks = @(Get-ImageTasks ($Scheduler.GetFolder('\')) $Image)
  $state = @{
    Tasks = @($tasks | ForEach-Object { @{ Path = $_.Path; Enabled = $_.Enabled; Running = ($_.State -eq 4) } })
    Worker = (@($processes | Where-Object { $_.CommandLine -match '\swork(?:\s|$)' }).Count -gt 0)
  }
  # Save before stopping anything so a failed install can restore the old worker.
  $state | ConvertTo-Json -Depth 5 | Set-Content -LiteralPath $StateFile -Encoding UTF8
  Invoke-WorkerStop $Image
  foreach ($task in $tasks) {
    $task.Enabled = $false
    $task.Stop(0)
  }
  $deadline = [DateTime]::UtcNow.AddSeconds(20)
  do {
    $remaining = @(Get-ImageProcesses $Image)
    foreach ($process in $remaining) {
      # Recheck the image on the process object immediately before terminating.
      $current = Get-CimInstance Win32_Process -Filter "ProcessId = $($process.ProcessId)"
      if ($current -and $current.ExecutablePath -eq $Image) {
        $result = Invoke-CimMethod -InputObject $current -MethodName Terminate -Arguments @{ Reason = [uint32]0 }
        if ($result.ReturnValue -ne 0) {
          throw "Cannot stop citadel.exe (PID $($process.ProcessId)); close it in Task Manager and retry setup."
        }
      }
    }
    if (!(Get-ImageProcesses $Image).Count) { return }
    Start-Sleep -Milliseconds 250
  } while ([DateTime]::UtcNow -lt $deadline)
  $ids = ((Get-ImageProcesses $Image) | ForEach-Object { $_.ProcessId }) -join ', '
  throw "citadel.exe is still running (PID $ids); close it in Task Manager and retry setup."
}

function Resume-InstallImage([string]$Image, [string]$StateFile, $Scheduler) {
  if (!(Test-Path -LiteralPath $StateFile)) { return }
  $state = Get-Content -LiteralPath $StateFile -Raw | ConvertFrom-Json
  $taskRestarted = $false
  foreach ($saved in $state.Tasks) {
    $task = $Scheduler.GetFolder('\').GetTask($saved.Path)
    $task.Enabled = $saved.Enabled
    if ($saved.Running) {
      if ($task.State -ne 4) { $null = $task.Run($null) }
      $taskRestarted = $true
    }
  }
  $workerStillRunning = @((Get-ImageProcesses $Image) | Where-Object { $_.CommandLine -match '\swork(?:\s|$)' }).Count -gt 0
  if ($state.Worker -and !$taskRestarted -and !$workerStillRunning) {
    $process = Start-Process -FilePath $Image -ArgumentList 'work --background' -WindowStyle Hidden -PassThru
    if (!$process.WaitForExit(10000) -or $process.ExitCode -ne 0) {
      throw 'Could not restart the worker; run citadel work --background.'
    }
  }
  Remove-Item -LiteralPath $StateFile
}

if ($MyInvocation.InvocationName -ne '.') {
  try {
    if ($Phase -eq 'Diagnose') { Write-Output (Get-ImageLockOwners $Image); exit 0 }
    if ($Phase -eq 'Resume' -and !(Test-Path -LiteralPath $StateFile)) { exit 0 }
    $scheduler = New-Object -ComObject Schedule.Service
    $scheduler.Connect()
    if ($Phase -eq 'Stop') { Stop-InstallImage $Image $StateFile $scheduler }
    else { Resume-InstallImage $Image $StateFile $scheduler }
  } catch {
    Write-Output $_.Exception.Message
    exit 1
  }
}
