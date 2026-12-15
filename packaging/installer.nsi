; Windows installer. Per-user: no admin prompt, installs to %LOCALAPPDATA%\Programs\audiomux,
; adds Start menu and desktop shortcuts, and shows up in Settings > Apps for uninstalling.
; build.sh passes VERSION, EXE (the built app), ICON and OUT.
Unicode true
!include "MUI2.nsh"
!include "FileFunc.nsh"

!define APP "AudioMux"
!define ID "audiomux" ; folders and the Run value; the app's appID, kept so upgrades land on existing installs
!define UNINST "Software\Microsoft\Windows\CurrentVersion\Uninstall\Audiomux"

Name "${APP}"
OutFile "${OUT}"
InstallDir "$LOCALAPPDATA\Programs\${ID}"
RequestExecutionLevel user
SetCompressor /SOLID lzma
BrandingText "${APP} ${VERSION}"

VIProductVersion "${VERSION}.0"
VIAddVersionKey "ProductName" "${APP}"
VIAddVersionKey "FileDescription" "${APP} setup"
VIAddVersionKey "ProductVersion" "${VERSION}"
VIAddVersionKey "FileVersion" "${VERSION}"
VIAddVersionKey "LegalCopyright" "MIT"

!define MUI_ICON "${ICON}"
!define MUI_UNICON "${ICON}"
!define MUI_WELCOMEPAGE_TEXT "This installs ${APP}, a control app for Sony WH-CH720N headphones and Galaxy Buds: battery, noise cancelling, equalizer, and the devices connected to them.$\r$\n$\r$\nPair your headphones in Windows Bluetooth settings first.$\r$\n$\r$\nClick Install to continue."
!define MUI_FINISHPAGE_RUN "$INSTDIR\${ID}.exe"
!define MUI_FINISHPAGE_RUN_TEXT "Open ${APP}"
!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"

Section
  nsExec::Exec 'taskkill /IM ${ID}.exe /F' ; an open copy would lock the file
  nsExec::Exec 'taskkill /IM SonyHeadset.exe /F' ; the pre-rename app
  SetOutPath "$INSTDIR"
  File "/oname=${ID}.exe" "${EXE}"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  Delete "$SMPROGRAMS\${APP}.lnk" ; overwriting would keep an older install's lowercase name
  Delete "$DESKTOP\${APP}.lnk"
  CreateShortcut "$SMPROGRAMS\${APP}.lnk" "$INSTDIR\${ID}.exe"
  CreateShortcut "$DESKTOP\${APP}.lnk" "$INSTDIR\${ID}.exe"
  WriteRegStr HKCU "${UNINST}" "DisplayName" "${APP}"
  WriteRegStr HKCU "${UNINST}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "${UNINST}" "DisplayIcon" "$INSTDIR\${ID}.exe"
  WriteRegStr HKCU "${UNINST}" "Publisher" "${APP}"
  WriteRegStr HKCU "${UNINST}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "${UNINST}" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegDWORD HKCU "${UNINST}" "NoModify" 1
  WriteRegDWORD HKCU "${UNINST}" "NoRepair" 1
  ${GetParameters} $R0 ; the app's own updates pass /S /relaunch to reopen it afterwards
  ClearErrors
  ${GetOptions} $R0 "/relaunch" $R1
  IfErrors +2
  Exec '"$INSTDIR\${ID}.exe"'
SectionEnd

Section "Uninstall"
  nsExec::Exec 'taskkill /IM ${ID}.exe /F'
  Delete "$INSTDIR\${ID}.exe"
  Delete "$INSTDIR\Uninstall.exe"
  RMDir "$INSTDIR"
  Delete "$SMPROGRAMS\${APP}.lnk"
  Delete "$DESKTOP\${APP}.lnk"
  RMDir /r "$LOCALAPPDATA\${ID}" ; WebView2 cache
  DeleteRegKey HKCU "${UNINST}"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "${ID}" ; Settings > Start when the computer starts
SectionEnd
