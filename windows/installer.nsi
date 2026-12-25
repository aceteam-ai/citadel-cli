Unicode true
!include LogicLib.nsh
RequestExecutionLevel user
Name "Citadel"
OutFile "${OUTPUT_FILE}"
InstallDir "$LOCALAPPDATA\Citadel"
ShowInstDetails show
ShowUninstDetails show
SetDateSave off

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
  ; An in-place install asks the old worker to stop before replacing its image.
  ; Older binaries may not have this command. The file operation decides success.
  IfFileExists "$INSTDIR\citadel.exe" 0 install_files
    ClearErrors
    ExecWait '"$INSTDIR\citadel.exe" worker stop' $0
    IfErrors install_stop_advisory
    StrCmp $0 0 install_files install_stop_advisory
install_stop_advisory:
  DetailPrint "Existing Citadel did not stop; attempting to replace its binary."
install_files:
  SetOutPath "$INSTDIR"
  !insertmacro WaitUntilReplaceable "$INSTDIR\citadel.exe"
  !ifdef DESKTOP_EXE
    !insertmacro WaitUntilReplaceable "$INSTDIR\citadel-desktop.exe"
  !endif
  ClearErrors
  File /oname=citadel.exe "${SOURCE_EXE}"
  IfErrors install_failed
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
  Goto install_done
install_failed:
  SetErrorLevel 1
  MessageBox MB_ICONSTOP|MB_OK "Citadel could not replace its files. They may be in use by a Citadel process. Close it and run setup again." /SD IDOK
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
  ; Only disable autostart if this installation owns the Run entry.
  ReadRegStr $1 HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "CitadelWorker"
  StrCmp $1 '"$INSTDIR\citadel.exe" work --background' uninstall_own_run remove_files_start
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
