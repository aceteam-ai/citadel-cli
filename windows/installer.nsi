Unicode true
RequestExecutionLevel user
Name "Citadel"
OutFile "${OUTPUT_FILE}"
InstallDir "$LOCALAPPDATA\Citadel"
ShowInstDetails show
ShowUninstDetails show

Section "Install"
  SetShellVarContext current
  SetOutPath "$INSTDIR"
  File /oname=citadel.exe "${SOURCE_EXE}"
  CreateShortCut "$SMPROGRAMS\Citadel.lnk" "$INSTDIR\citadel.exe" "local setup"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "DisplayName" "Citadel"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "NoModify" 1
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel" "NoRepair" 1
SectionEnd

Function .onInstSuccess
  IfSilent done
  ExecShell "open" "$INSTDIR\citadel.exe" "local setup"
done:
FunctionEnd

Section "Uninstall"
  SetShellVarContext current
  Delete "$SMPROGRAMS\Citadel.lnk"
  Delete "$INSTDIR\citadel.exe"
  Delete "$INSTDIR\Uninstall.exe"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\Citadel"
  RMDir "$INSTDIR"
SectionEnd
