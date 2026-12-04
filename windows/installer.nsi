Unicode true
RequestExecutionLevel user
Name "Citadel"
OutFile "${OUTPUT_FILE}"
InstallDir "$LOCALAPPDATA\Citadel"
ShowInstDetails show
ShowUninstDetails show
SetDateSave off

Section "Install"
  SetShellVarContext current
  ; An in-place install stops the old per-user supervisor before replacing its image.
  ; Autostart remains configured, but the worker restarts at the next sign-in.
  IfFileExists "$INSTDIR\citadel.exe" 0 install_files
    ClearErrors
    ExecWait '"$INSTDIR\citadel.exe" worker stop' $0
    IfErrors install_failed
    StrCmp $0 0 install_files install_failed
install_files:
  SetOutPath "$INSTDIR"
  ClearErrors
  File /oname=citadel.exe "${SOURCE_EXE}"
  IfErrors install_failed
  CreateShortCut "$SMPROGRAMS\Citadel.lnk" "$INSTDIR\citadel.exe" "local setup"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "DisplayName" "Citadel"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "NoModify" 1
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "NoRepair" 1
  Goto install_done
install_failed:
  SetErrorLevel 1
  MessageBox MB_ICONSTOP|MB_OK "Citadel could not stop or replace the existing worker. Close it and run setup again." /SD IDOK
  Quit
install_done:
SectionEnd

Function .onInstSuccess
  IfSilent done
  ExecShell "open" "$INSTDIR\citadel.exe" "local setup"
done:
FunctionEnd

Section "Uninstall"
  SetShellVarContext current
  IfFileExists "$INSTDIR\citadel.exe" 0 remove_files
    ClearErrors
    ExecWait '"$INSTDIR\citadel.exe" worker stop' $0
    IfErrors uninstall_failed
    StrCmp $0 0 0 uninstall_failed
    ClearErrors
    ExecWait '"$INSTDIR\citadel.exe" worker autostart disable' $0
    IfErrors uninstall_failed
    StrCmp $0 0 remove_files uninstall_failed
remove_files:
  ; If an earlier partial uninstall removed the binary, clear its owned Run value.
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "CitadelWorker"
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
  MessageBox MB_ICONSTOP|MB_OK "Citadel could not stop or remove its worker. Run the uninstaller again after closing it." /SD IDOK
  Quit
uninstall_done:
SectionEnd
