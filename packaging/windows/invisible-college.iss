; Invisible College for Windows: a per-user install (no administrator rights), unsigned while we test.
; Built in CI: iscc /DAppVersion=... /DBundleDir=... /DOutDir=... packaging\windows\invisible-college.iss
#ifndef AppVersion
  #define AppVersion "0.0.0-dev"
#endif
#ifndef BundleDir
  #define BundleDir "..\..\dist\bundle-windows-amd64"
#endif
; the app icon, the vesica eye (tray/icon: go run ./cmd/icon -ico ...), when the bundle has it
#if FileExists(BundleDir + "\InvisibleCollege.ico")
  #define HaveIcon
  #define IconParam '; IconFilename: "{app}\InvisibleCollege.ico"'
#else
  #define IconParam ''
#endif
#ifndef OutDir
  #define OutDir "..\..\dist"
#endif

[Setup]
AppId={{6E1C2F0B-8B7D-4C55-9C3E-1F4A2B7D9E10}
AppName=Invisible College
AppVersion={#AppVersion}
AppVerName=Invisible College {#AppVersion}
AppPublisher=Invisible College
DefaultDirName={localappdata}\Programs\Invisible College
DefaultGroupName=Invisible College
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputDir={#OutDir}
OutputBaseFilename=InvisibleCollection-Setup-{#AppVersion}-windows-amd64
Compression=lzma2/max
SolidCompression=yes
WizardStyle=modern
UninstallDisplayName=Invisible College
#ifdef HaveIcon
SetupIconFile={#BundleDir}\InvisibleCollege.ico
UninstallDisplayIcon={app}\InvisibleCollege.ico
#else
UninstallDisplayIcon={app}\dixie-tray.exe
#endif
CloseApplications=yes
RestartApplications=no
LicenseFile={#BundleDir}\licenses\NOTICE.txt
InfoBeforeFile={#BundleDir}\READ-ME-FIRST.txt

[Tasks]
Name: "autostart"; Description: "Start Invisible College when I log in"; Flags: unchecked
Name: "desktopicon"; Description: "Create a desktop shortcut"; Flags: unchecked

[Files]
Source: "{#BundleDir}\*"; DestDir: "{app}"; Flags: recursesubdirs createallsubdirs ignoreversion

[Icons]
Name: "{group}\Invisible College"; Filename: "{app}\dixie-tray.exe"{#IconParam}; Comment: "Open Invisible College"
Name: "{group}\Uninstall Invisible College"; Filename: "{uninstallexe}"
Name: "{userdesktop}\Invisible College"; Filename: "{app}\dixie-tray.exe"{#IconParam}; Tasks: desktopicon
Name: "{userstartup}\Invisible College"; Filename: "{app}\dixie-tray.exe"; Tasks: autostart

[Run]
Filename: "{app}\dixie-tray.exe"; Description: "Start Invisible College now"; Flags: nowait postinstall skipifsilent
; an update from the tray (dixie update install: /SILENT /UPDATE=1): start the tray again when it is done
Filename: "{app}\dixie-tray.exe"; Flags: nowait; Check: IsUpdate

[UninstallRun]
; stop the server (and its Postgres) before the files go
Filename: "{app}\dixie.exe"; Parameters: "stop"; Flags: runhidden waituntilterminated; RunOnceId: "StopServer"

[Code]
const DataDirName = 'Invisible College';

function DataDir(): String;
begin
  Result := ExpandConstant('{localappdata}\') + DataDirName;
end;

{ /UPDATE=1 on the command line: the tray's own update, which restarts the tray at the end }
function IsUpdate(): Boolean;
begin
  Result := ExpandConstant('{param:UPDATE|0}') = '1';
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var Code: Integer;
begin
  { an upgrade: stop the running server first, so its files (and Postgres's DLLs) are free }
  if FileExists(ExpandConstant('{app}\dixie.exe')) then
    Exec(ExpandConstant('{app}\dixie.exe'), 'stop', '', SW_HIDE, ewWaitUntilTerminated, Code);
  Result := '';
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
    RegDeleteValue(HKEY_CURRENT_USER, 'Software\Microsoft\Windows\CurrentVersion\Run', 'Invisible College');
  if CurUninstallStep = usPostUninstall then
  begin
    { your library, settings and database stay unless you say otherwise }
    if (not UninstallSilent) and DirExists(DataDir()) then
      if MsgBox('Also delete your library, settings and database?' + #13#10 + #13#10 + DataDir() + #13#10 + #13#10 +
                'Choose No to keep them for a later install.', mbConfirmation, MB_YESNO or MB_DEFBUTTON2) = IDYES then
        DelTree(DataDir(), True, True, True);
  end;
end;
