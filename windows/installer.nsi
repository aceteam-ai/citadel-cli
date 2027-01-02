Unicode true
!include LogicLib.nsh
RequestExecutionLevel user
Name "Citadel"
OutFile "${OUTPUT_FILE}"
InstallDir "$LOCALAPPDATA\Citadel"
ShowInstDetails show
ShowUninstDetails show
SetDateSave off

Var UpgradeError

; DESKTOP_EXE is the desktop app. Without it (arm64) this is a CLI-only setup.

; Ask a running desktop app to exit. The app then closes its setup child's
; stdin. Advisory: the file operations below decide success.
!macro QuitDesktopApp EXE
  ClearErrors
  ExecWait '"${EXE}" --quit' $0
  ${If} ${Errors}
  ${OrIf} $0 <> 0
    DetailPrint "The Citadel app did not confirm that it closed."
  ${EndIf}
!macroend

; Windows refuses write access to a running image. Wait up to 20 seconds for a
; stopping process (the setup child may roll back an enrollment first).
!macro WaitUntilReplaceable FILE
  StrCpy $2 0
  ${DoWhile} $2 < 40
    ${IfNot} ${FileExists} "${FILE}"
      ${ExitDo}
    ${EndIf}
    ClearErrors
    FileOpen $3 "${FILE}" a
    ${IfNot} ${Errors}
      FileClose $3
      ${ExitDo}
    ${EndIf}
    Sleep 500
    IntOp $2 $2 + 1
  ${Loop}
!macroend

!ifdef EXPORT_UNINSTALLER
  ; The signing stage copies this generated uninstaller out for signing.
  !uninstfinalize 'python3 -I -B ../scripts/export-nsis-uninstaller.py "%1"' = 0
!endif

Section "Install"
  SetShellVarContext current
  !ifdef DESKTOP_EXE
    ; Use the bundled app to send the request: an older installed app may not
    ; know --quit and would open a window instead.
    InitPluginsDir
    File "/oname=$PLUGINSDIR\citadel-desktop-quit.exe" "${DESKTOP_EXE}"
    !insertmacro QuitDesktopApp "$PLUGINSDIR\citadel-desktop-quit.exe"
  !endif
  InitPluginsDir
  File "/oname=$PLUGINSDIR\upgrade.ps1" "upgrade.ps1"
  File "/oname=$PLUGINSDIR\citadel-new.exe" "${SOURCE_EXE}"
  IfFileExists "$INSTDIR\citadel.exe" 0 install_files
    nsExec::ExecToStack /TIMEOUT=60000 '"$SYSDIR\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\upgrade.ps1" Stop "$INSTDIR\citadel.exe" "$PLUGINSDIR\upgrade-state.json"'
    Pop $0
    Pop $UpgradeError
    StrCmp $0 0 install_files install_failed
install_files:
  SetOutPath "$INSTDIR"
  !insertmacro WaitUntilReplaceable "$INSTDIR\citadel.exe"
  !ifdef DESKTOP_EXE
    !insertmacro WaitUntilReplaceable "$INSTDIR\citadel-desktop.exe"
  !endif
  ; CopyFile reports failure without NSIS's Abort/Retry/Ignore extraction UI.
  ; Never offer Ignore: that would leave a new desktop with an old CLI.
  System::Call 'kernel32::CopyFileW(w "$PLUGINSDIR\citadel-new.exe", w "$INSTDIR\citadel.exe", i 0) i .r0'
  StrCmp $0 0 install_locked
  !ifdef DESKTOP_EXE
    File /oname=citadel-desktop.exe "${DESKTOP_EXE}"
    IfErrors install_failed
    CreateShortCut "$SMPROGRAMS\Citadel.lnk" "$INSTDIR\citadel-desktop.exe"
    CreateShortCut "$SMPROGRAMS\Citadel browser setup.lnk" "$INSTDIR\citadel.exe" "local setup"
  !else
    CreateShortCut "$SMPROGRAMS\Citadel.lnk" "$INSTDIR\citadel.exe" "local setup"
  !endif
  !ifdef SIGNED_UNINSTALLER
    File /oname=Uninstall.exe "${SIGNED_UNINSTALLER}"
  !else
    WriteUninstaller "$INSTDIR\Uninstall.exe"
  !endif
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "DisplayName" "Citadel"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "NoModify" 1
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "NoRepair" 1
  nsExec::ExecToStack /TIMEOUT=30000 '"$SYSDIR\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\upgrade.ps1" Resume "$INSTDIR\citadel.exe" "$PLUGINSDIR\upgrade-state.json"'
  Pop $0
  Pop $UpgradeError
  StrCmp $0 0 install_done install_failed
install_locked:
  nsExec::ExecToStack /TIMEOUT=15000 '"$SYSDIR\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\upgrade.ps1" Diagnose "$INSTDIR\citadel.exe"'
  Pop $0
  Pop $UpgradeError
install_failed:
  ; Restore tasks and the old worker even when replacement fails.
  nsExec::ExecToStack /TIMEOUT=30000 '"$SYSDIR\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\upgrade.ps1" Resume "$INSTDIR\citadel.exe" "$PLUGINSDIR\upgrade-state.json"'
  Pop $0
  Pop $1
  SetErrorLevel 1
  MessageBox MB_ICONSTOP|MB_OK "Citadel could not replace its files. $UpgradeError Close applications using Citadel and run setup again." /SD IDOK
  Quit
install_done:
SectionEnd

Function .onInstSuccess
  IfSilent done
  !ifdef DESKTOP_EXE
    ExecShell "open" "$INSTDIR\citadel-desktop.exe"
  !else
    ExecShell "open" "$INSTDIR\citadel.exe" "local setup"
  !endif
done:
FunctionEnd

!ifndef SIGNED_UNINSTALLER
; Push the executable path, then the Run value; pops 1 when the value starts
; that executable and 0 otherwise. Arguments are ignored. Comparison ignores
; case and treats / as \, like Windows paths. A quoted path ends at its closing
; quote, which must end the value or be followed by a space or tab. An unquoted
; value matches when it starts with the path followed by the end, a space or a
; tab, which also covers an unquoted path containing spaces. Any other value,
; including a path that only shares a prefix, is not a match.
Function un.RunValueStarts
  Exch $R0 ; Run value
  Exch
  Exch $R1 ; executable path
  Push $R2
  Push $R3
  Push $R4
  Push $R5
  Push $R6
  StrCpy $R6 0
  ; Turn / into \ in both strings.
  StrCpy $R5 0
  ${DoWhile} $R5 < 2
    ${If} $R5 == 0
      StrCpy $R2 $R0
    ${Else}
      StrCpy $R2 $R1
    ${EndIf}
    StrCpy $R3 ""
    StrLen $R4 $R2
    ${DoWhile} $R4 > 0
      StrCpy $R6 $R2 1
      StrCpy $R2 $R2 "" 1
      ${If} $R6 == "/"
        StrCpy $R6 "\"
      ${EndIf}
      StrCpy $R3 "$R3$R6"
      IntOp $R4 $R4 - 1
    ${Loop}
    ${If} $R5 == 0
      StrCpy $R0 $R3
    ${Else}
      StrCpy $R1 $R3
    ${EndIf}
    IntOp $R5 $R5 + 1
  ${Loop}
  StrCpy $R6 0
  ; Skip leading blanks.
  ${Do}
    StrCpy $R2 $R0 1
    ${If} $R2 == " "
    ${OrIf} $R2 == "$\t"
      StrCpy $R0 $R0 "" 1
    ${Else}
      ${ExitDo}
    ${EndIf}
  ${Loop}
  StrLen $R4 $R1
  ${If} $R4 > 0
    StrCpy $R2 $R0 1
    ${If} $R2 == '"'
      ; Quoted: the path is everything up to the next quote.
      StrCpy $R0 $R0 "" 1
      StrCpy $R2 $R0 $R4
      StrCpy $R3 $R0 2 $R4
      ${If} $R2 == $R1
        ${If} $R3 == '"'
        ${OrIf} $R3 == '" '
        ${OrIf} $R3 == '"$\t'
          StrCpy $R6 1
        ${EndIf}
      ${EndIf}
    ${Else}
      StrCpy $R2 $R0 $R4
      StrCpy $R3 $R0 1 $R4
      ${If} $R2 == $R1
        ${If} $R3 == ""
        ${OrIf} $R3 == " "
        ${OrIf} $R3 == "$\t"
          StrCpy $R6 1
        ${EndIf}
      ${EndIf}
    ${EndIf}
  ${EndIf}
  StrCpy $R0 $R6
  Pop $R6
  Pop $R5
  Pop $R4
  Pop $R3
  Pop $R2
  Pop $R1
  Exch $R0
FunctionEnd

Section "Uninstall"
  SetShellVarContext current
  !ifdef DESKTOP_EXE
    ${If} ${FileExists} "$INSTDIR\citadel-desktop.exe"
      !insertmacro QuitDesktopApp "$INSTDIR\citadel-desktop.exe"
    ${EndIf}
    ; The app's own sign-in entry, only when it starts this installation's app.
    ReadRegStr $1 HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "CitadelDesktop"
    StrLen $2 '"$INSTDIR\citadel-desktop.exe"'
    StrCpy $1 $1 $2
    ${If} $1 == '"$INSTDIR\citadel-desktop.exe"'
      DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "CitadelDesktop"
    ${EndIf}
  !endif
  ; Only disable autostart if the Run entry starts this installation's binary,
  ; whatever arguments it passes.
  ReadRegStr $1 HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "CitadelWorker"
  Push "$INSTDIR\citadel.exe"
  Push $1
  Call un.RunValueStarts
  Pop $1
  StrCmp $1 1 uninstall_own_run remove_files_start
uninstall_own_run:
  IfFileExists "$INSTDIR\citadel.exe" 0 remove_own_run
    ClearErrors
    ExecWait '"$INSTDIR\citadel.exe" worker autostart disable' $0
    IfErrors uninstall_autostart_advisory
    StrCmp $0 0 remove_own_run uninstall_autostart_advisory
uninstall_autostart_advisory:
  DetailPrint "Existing Citadel could not disable autostart; removing this installation's Run entry."
remove_own_run:
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "CitadelWorker"
remove_files_start:
  IfFileExists "$INSTDIR\citadel.exe" 0 remove_files
    ClearErrors
    ExecWait '"$INSTDIR\citadel.exe" worker stop' $0
    IfErrors uninstall_stop_advisory
    StrCmp $0 0 remove_files uninstall_stop_advisory
uninstall_stop_advisory:
  DetailPrint "Existing Citadel did not stop; attempting to remove its binary."
remove_files:
  !insertmacro WaitUntilReplaceable "$INSTDIR\citadel.exe"
  !ifdef DESKTOP_EXE
    !insertmacro WaitUntilReplaceable "$INSTDIR\citadel-desktop.exe"
    ClearErrors
    Delete "$INSTDIR\citadel-desktop.exe"
    IfErrors uninstall_failed
    IfFileExists "$INSTDIR\citadel-desktop.exe" uninstall_failed
    Delete "$SMPROGRAMS\Citadel browser setup.lnk"
    ; Only the WebView2 cache. Its processes outlive the app for a moment.
    StrCpy $2 0
    ${DoWhile} $2 < 20
      RMDir /r "$LOCALAPPDATA\ai.aceteam.citadel\EBWebView"
      ${IfNot} ${FileExists} "$LOCALAPPDATA\ai.aceteam.citadel\EBWebView\*.*"
        ${ExitDo}
      ${EndIf}
      Sleep 500
      IntOp $2 $2 + 1
    ${Loop}
    RMDir "$LOCALAPPDATA\ai.aceteam.citadel"
  !endif
  ClearErrors
  Delete "$INSTDIR\citadel.exe"
  IfErrors uninstall_failed
  IfFileExists "$INSTDIR\citadel.exe" uninstall_failed
  Delete "$SMPROGRAMS\Citadel.lnk"
  Delete "$INSTDIR\citadel.exe.old"
  Delete "$INSTDIR\Uninstall.exe"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel"
  RMDir "$INSTDIR"
  Goto uninstall_done
uninstall_failed:
  SetErrorLevel 1
  MessageBox MB_ICONSTOP|MB_OK "Citadel could not remove its files. They may be in use by a Citadel process. Close it and run the uninstaller again." /SD IDOK
  Quit
uninstall_done:
SectionEnd
!endif
