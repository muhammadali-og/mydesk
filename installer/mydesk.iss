; MyDesk installer (Inno Setup 6)
;   ISCC.exe installer\mydesk.iss        ->  installer\Output\MyDesk-Setup-3.0.0.exe
; Expects ..\dist\mydesk.exe (the GUI build, see scripts\build.ps1).

#define AppName "MyDesk"
#define AppVersion "4.0.0"
#define AppExe "mydesk.exe"

[Setup]
AppId={{5B7C1E52-9A63-4F0D-8C2A-7D3E4A1B6F90}
AppName={#AppName}
AppVersion={#AppVersion}
AppVerName={#AppName} {#AppVersion}
AppPublisher=MyDesk
DefaultDirName={autopf}\{#AppName}
DefaultGroupName={#AppName}
DisableProgramGroupPage=yes
; per-machine install (Program Files); the service and firewall rule need it
PrivilegesRequired=admin
UsedUserAreasWarning=no
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
SetupIconFile=..\host\winres\icon.ico
UninstallDisplayIcon={app}\{#AppExe}
UninstallDisplayName={#AppName}
OutputDir=Output
OutputBaseFilename=MyDesk-Setup-{#AppVersion}
VersionInfoVersion={#AppVersion}.0
VersionInfoProductName={#AppName}
VersionInfoDescription={#AppName} Setup
Compression=lzma2/max
SolidCompression=yes
WizardStyle=modern
; we stop the running app ourselves (see PrepareToInstall)
CloseApplications=no

[Tasks]
Name: "desktopicon"; Description: "Create a &desktop shortcut"; GroupDescription: "Shortcuts:"; Flags: unchecked
Name: "autostart"; Description: "Start MyDesk with &Windows (minimized in the tray)"; GroupDescription: "Options:"
Name: "firewall"; Description: "Allow MyDesk through the Windows &Firewall (needed for direct peer-to-peer connections)"; GroupDescription: "Options:"
Name: "service"; Description: "&Reach this PC when nobody is at it: also at the lock screen and after a restart (runs as a Windows service)"; GroupDescription: "Options:"; Flags: unchecked

[Files]
Source: "..\dist\{#AppExe}"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\{#AppName}"; Filename: "{app}\{#AppExe}"
Name: "{autodesktop}\{#AppName}"; Filename: "{app}\{#AppExe}"; Tasks: desktopicon

[Run]
; Start with Windows: an entry in the installing user's list of startup apps, the same
; thing the app's own "Start with Windows" switch does
Filename: "{app}\{#AppExe}"; Parameters: "-autostart keep"; Flags: runhidden waituntilterminated runasoriginaluser; \
    Tasks: autostart; StatusMsg: "Setting up Start with Windows..."
; firewall rule for direct P2P (inbound UDP/TCP for the program, any profile)
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#AppName}"" program=""{app}\{#AppExe}"""; \
    Flags: runhidden; Tasks: firewall
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall add rule name=""{#AppName}"" dir=in action=allow program=""{app}\{#AppExe}"" enable=yes profile=any"; \
    Flags: runhidden; Tasks: firewall; StatusMsg: "Adding firewall rule..."
; service mode (also re-registers an already installed service after an upgrade)
Filename: "{app}\{#AppExe}"; Parameters: "-service install"; Flags: runhidden waituntilterminated; \
    Check: WantService; StatusMsg: "Installing the MyDesk service..."
; start the app as the normal user, not elevated
Filename: "{app}\{#AppExe}"; Description: "Launch {#AppName}"; Flags: nowait postinstall skipifsilent runasoriginaluser

[UninstallRun]
Filename: "{app}\{#AppExe}"; Parameters: "-service uninstall"; Flags: runhidden waituntilterminated; RunOnceId: "RemoveService"
Filename: "{app}\{#AppExe}"; Parameters: "-autostart remove"; Flags: runhidden waituntilterminated; RunOnceId: "RemoveAutostart"
Filename: "{sys}\taskkill.exe"; Parameters: "/F /IM {#AppExe}"; Flags: runhidden waituntilterminated; RunOnceId: "KillApp"
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#AppName}"" program=""{app}\{#AppExe}"""; \
    Flags: runhidden waituntilterminated; RunOnceId: "RemoveFirewall"

[Code]
var
  ServiceExisted: Boolean;

function ServiceKeyExists(): Boolean;
begin
  Result := RegKeyExists(HKLM, 'SYSTEM\CurrentControlSet\Services\MyDesk');
end;

function WantService(): Boolean;
begin
  Result := WizardIsTaskSelected('service') or ServiceExisted;
end;

function InitializeSetup(): Boolean;
begin
  ServiceExisted := ServiceKeyExists();
  Result := True;
end;

// Stop the service and the app so the exe can be replaced (upgrade / reinstall).
function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Code: Integer;
begin
  if ServiceExisted then
    Exec(ExpandConstant('{sys}\sc.exe'), 'stop MyDesk', '', SW_HIDE, ewWaitUntilTerminated, Code);
  Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /IM {#AppExe}', '', SW_HIDE, ewWaitUntilTerminated, Code);
  Sleep(800);
  Result := '';
end;

function WebView2Installed(): Boolean;
var
  V: String;
begin
  Result := RegQueryStringValue(HKLM, 'SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}', 'pv', V)
    or RegQueryStringValue(HKCU, 'Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}', 'pv', V);
  Result := Result and (V <> '') and (V <> '0.0.0.0');
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if (CurStep = ssPostInstall) and (not WizardSilent) and (not WebView2Installed()) then
    MsgBox('MyDesk needs the Microsoft Edge WebView2 Runtime, which was not found on this PC.' + #13#10 +
           'Install it from https://go.microsoft.com/fwlink/p/?LinkId=2124703 before starting MyDesk.', mbInformation, MB_OK);
end;

// User data (ID, password, address book) is kept on purpose; only startup entries go.
// (-autostart remove above does it for the user who uninstalls; this is the same for an elevated uninstall.)
procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
  begin
    RegDeleteValue(HKCU, 'Software\Microsoft\Windows\CurrentVersion\Run', '{#AppName}');
    RegDeleteValue(HKCU, 'Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run', '{#AppName}');
  end;
end;
