; Inno Setup script for Tidecomb — NOT currently used for releases.
;
; The plain zip (build-zip.ps1) + cleanup.bat already meets the concrete v1
; requirement (leaves nothing behind on uninstall) without adding Inno Setup
; as a second build-tool dependency. This script is kept ready in case a
; future tester finds "unzip, read the README, run start.bat" confusing —
; see packaging/windows/README.md, "A friendlier installer, if it's ever
; needed."
;
; To build: install Inno Setup (https://jrsoftware.org/isinfo.php, or
; `winget install JRSoftware.InnoSetup`), stage a build with build-zip.ps1's
; staging step (or point [Files] Source at dist\windows\<name>\ directly),
; then:
;   iscc packaging\windows\installer.iss /DMyAppVersion=0.1.0

#define MyAppName "Tidecomb"
#ifndef MyAppVersion
  #define MyAppVersion "0.0.0-dev"
#endif

[Setup]
; Generate this GUID once (Tools > Generate GUID in the Inno Setup IDE, or
; any GUID generator) and keep it FIXED across every release — it's what
; lets Windows treat a newer version's installer as an upgrade of the same
; app rather than a second, duplicate Add/Remove Programs entry.
AppId={{00000000-0000-0000-0000-000000000000}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
; Per-user install, no admin/UAC prompt — matches tidecomb's own data paths, which
; are already per-user (%AppData%, %LocalAppData%).
DefaultDirName={localappdata}\Programs\Tidecomb
DefaultGroupName=Tidecomb
PrivilegesRequired=lowest
OutputDir=..\..\dist\windows
OutputBaseFilename=Tidecomb-Setup-{#MyAppVersion}
Compression=lzma2
SolidCompression=yes
DisableProgramGroupPage=yes
; "InfoBefore", not "License" — the AGPL asks for no acceptance to run the
; program, and NOTICE.txt is mostly a list of bundled third-party components,
; so a page that implies EULA acceptance would be wrong. This just shows the notice.
InfoBeforeFile=NOTICE.txt

[Files]
; Points at a staged build directory — adjust to wherever build-zip.ps1 (or
; a shared staging step) leaves tidecomb.exe + bin\ + docs before this runs.
Source: "stage\*"; DestDir: "{app}"; Flags: recursesubdirs ignoreversion

[Icons]
Name: "{group}\Tidecomb"; Filename: "{app}\start.bat"; WorkingDir: "{app}"
Name: "{group}\Uninstall Tidecomb"; Filename: "{uninstallexe}"
Name: "{userdesktop}\Tidecomb"; Filename: "{app}\start.bat"; WorkingDir: "{app}"; Tasks: desktopicon

[Tasks]
Name: "desktopicon"; Description: "Create a &desktop shortcut"; GroupDescription: "Additional shortcuts:"

[Run]
Filename: "{app}\start.bat"; Description: "Launch Tidecomb"; Flags: postinstall nowait skipifsilent

[Code]
// tidecomb writes its DB and thumbnail cache outside {app} (see README-windows.txt
// for the exact paths). The default uninstall has no idea those exist —
// leaving them is the "garbage nobody cleans up" problem cleanup.bat also
// solves for the zip build, but deleting them unconditionally would destroy
// a tester's library index on what might just be a version upgrade. Ask,
// once, after the program files are already gone — same principle as
// cleanup.bat, just expressed through Inno's uninstall hook.
procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  DataDir, CacheDir: String;
  Response: Integer;
begin
  if CurUninstallStep = usPostUninstall then
  begin
    DataDir := ExpandConstant('{userappdata}\tidecomb');
    CacheDir := ExpandConstant('{localappdata}\tidecomb');
    if DirExists(DataDir) or DirExists(CacheDir) then
    begin
      Response := MsgBox(
        'Also delete your Tidecomb library index and thumbnail cache?' + #13#10#13#10 +
        DataDir + #13#10 + CacheDir + #13#10#13#10 +
        'Choose No to keep this data (e.g. if you plan to reinstall).',
        mbConfirmation, MB_YESNO);
      if Response = IDYES then
      begin
        DelTree(DataDir, True, True, True);
        DelTree(CacheDir, True, True, True);
      end;
    end;
  end;
end;
