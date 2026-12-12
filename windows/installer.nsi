Unicode true
RequestExecutionLevel user
Name "Citadel"
OutFile "${OUTPUT_FILE}"
InstallDir "$LOCALAPPDATA\Citadel"
ShowInstDetails show
ShowUninstDetails show
SetDateSave off

!ifdef EXPORT_UNINSTALLER
  ; The signing stage copies this generated uninstaller out for signing.
  !uninstfinalize 'python3 -I -B ../scripts/export-nsis-uninstaller.py "%1"' = 0
!endif

Section "Install"
  SetShellVarContext current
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
  ClearErrors
  File /oname=citadel.exe "${SOURCE_EXE}"
  IfErrors install_failed
  CreateShortCut "$SMPROGRAMS\Citadel.lnk" "$INSTDIR\citadel.exe" "local setup"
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
  MessageBox MB_ICONSTOP|MB_OK "Citadel could not replace its binary. It may be in use by a Citadel process. Close it and run setup again." /SD IDOK
  Quit
install_done:
SectionEnd

Function .onInstSuccess
  IfSilent done
  ExecShell "open" "$INSTDIR\citadel.exe" "local setup"
done:
FunctionEnd

!ifndef SIGNED_UNINSTALLER
Section "Uninstall"
  SetShellVarContext current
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
  MessageBox MB_ICONSTOP|MB_OK "Citadel could not remove its binary. It may be in use by a Citadel process. Close it and run the uninstaller again." /SD IDOK
  Quit
uninstall_done:
SectionEnd
!endif
