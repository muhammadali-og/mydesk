; MyDesk installer (Inno Setup 6)
;   ISCC.exe installer\mydesk.iss        ->  installer\Output\MyDesk-Setup-<version>.exe
; Expects ..\dist\mydesk.exe (the GUI build, see scripts\build.ps1).

#define AppName "MyDesk"
#define AppVersion "4.1.0"
#define AppExe "mydesk.exe"

[Setup]
AppId={{5B7C1E52-9A63-4F0D-8C2A-7D3E4A1B6F90}
AppName={#AppName}
AppVersion={#AppVersion}
AppVerName={#AppName} {#AppVersion}
AppPublisher=MyDesk
DefaultDirName={autopf}\{#AppName}
DefaultGroupName={#AppName}
; Nothing to decide: one page with Install. What can be chosen is chosen in the app's Settings.
DisableProgramGroupPage=yes
DisableDirPage=yes
DisableReadyMemo=yes
; For this user only, so Windows doesn't ask for an administrator. A MyDesk that an administrator installed
; (all before 4.1) is updated where it is, see InitializeSetup.
PrivilegesRequired=lowest
PrivilegesRequiredOverridesAllowed=commandline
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

[Messages]
WizardReady=Install MyDesk
ReadyLabel1=See and control your other devices, and let others help you on this PC.
ReadyLabel2b=Click Install. Everything can be changed later in MyDesk, under Settings.

[Files]
Source: "..\dist\{#AppExe}"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\{#AppName}"; Filename: "{app}\{#AppExe}"
Name: "{autodesktop}\{#AppName}"; Filename: "{app}\{#AppExe}"; Check: FirstInstall

[Run]
; Start with Windows: an entry in the installing user's list of startup apps, the same
; thing the app's own "Start with Windows" switch does; if that is off, it stays off
Filename: "{app}\{#AppExe}"; Parameters: "-autostart keep"; Flags: runhidden waituntilterminated runasoriginaluser; \
    StatusMsg: "Setting up Start with Windows..."
; firewall rule for direct P2P (inbound UDP/TCP for the program, any profile). Without it devices still find
; each other: MyDesk sends first, and Windows lets the answers in
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#AppName}"" program=""{app}\{#AppExe}"""; \
    Flags: runhidden; Check: IsAdminInstallMode
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall add rule name=""{#AppName}"" dir=in action=allow program=""{app}\{#AppExe}"" enable=yes profile=any"; \
    Flags: runhidden; Check: IsAdminInstallMode; StatusMsg: "Adding firewall rule..."
; an update of a PC where Administrator was chosen in Settings: the service gets the new version too
Filename: "{app}\{#AppExe}"; Parameters: "-service install"; Flags: runhidden waituntilterminated; \
    Check: HasService and IsAdminInstallMode; StatusMsg: "Updating the MyDesk service..."
Filename: "{app}\{#AppExe}"; Parameters: "-service install"; Verb: runas; Flags: shellexec runhidden waituntilterminated; \
    Check: HasService and not IsAdminInstallMode; StatusMsg: "Updating the MyDesk service: Windows asks for your approval..."
; start the app as the normal user, not elevated
Filename: "{app}\{#AppExe}"; Description: "Open {#AppName}"; Flags: nowait postinstall skipifsilent runasoriginaluser

[UninstallRun]
Filename: "{app}\{#AppExe}"; Parameters: "-service uninstall"; Flags: runhidden waituntilterminated; RunOnceId: "RemoveService"; Check: IsAdminInstallMode
Filename: "{app}\{#AppExe}"; Parameters: "-autostart remove"; Flags: runhidden waituntilterminated; RunOnceId: "RemoveAutostart"
Filename: "{sys}\taskkill.exe"; Parameters: "/F /IM {#AppExe}"; Flags: runhidden waituntilterminated; RunOnceId: "KillApp"
Filename: "{sys}\netsh.exe"; Parameters: "advfirewall firewall delete rule name=""{#AppName}"" program=""{app}\{#AppExe}"""; \
    Flags: runhidden waituntilterminated; RunOnceId: "RemoveFirewall"; Check: IsAdminInstallMode

[Code]
var
  ServiceExisted, UpdatesOlder: Boolean;

function ServiceKeyExists(): Boolean;
begin
  Result := RegKeyExists(HKLM, 'SYSTEM\CurrentControlSet\Services\MyDesk');
end;

function HasService(): Boolean;
begin
  Result := ServiceExisted;
end;

function FirstInstall(): Boolean;
begin
  Result := not UpdatesOlder;
end;

const
  UninstallKey = 'Software\Microsoft\Windows\CurrentVersion\Uninstall\{5B7C1E52-9A63-4F0D-8C2A-7D3E4A1B6F90}_is1';

// MyDesk is in Program Files: start again as an installer for all users, or there would be two of them.
// UsePreviousPrivileges does this only together with a question at every new install.
procedure InstallForAll();
var
  I, Code: Integer;
  P, Params: String;
begin
  Params := '/ALLUSERS';
  for I := 1 to ParamCount do
  begin
    P := Uppercase(ParamStr(I));
    if (P = '/SILENT') or (P = '/VERYSILENT') or (P = '/SUPPRESSMSGBOXES') or (P = '/NORESTART') then
      Params := Params + ' ' + P
    else if Pos('/LOG', P) = 1 then   // a file of its own: this one is still in use
      Params := Params + ' /LOG';
  end;
  // Exec and CopyFile refuse the installer's own file, so Windows' start command does it. It asks for the administrator itself.
  Exec(ExpandConstant('{cmd}'), '/c start "" /wait "' + ExpandConstant('{srcexe}') + '" ' + Params, '', SW_HIDE, ewWaitUntilTerminated, Code);
  Log(Format('the installer for all users ended with %d', [Code]));
end;

function InitializeSetup(): Boolean;
begin
  ServiceExisted := ServiceKeyExists();
  UpdatesOlder := RegKeyExists(HKA, UninstallKey);
  Result := IsAdminInstallMode or not RegKeyExists(HKLM, UninstallKey);
  if not Result then
    InstallForAll();
end;

// Stop the service and the app so the exe can be replaced (upgrade / reinstall).
function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  Code: Integer;
begin
  if ServiceExisted and IsAdminInstallMode then
    Exec(ExpandConstant('{sys}\sc.exe'), 'stop MyDesk', '', SW_HIDE, ewWaitUntilTerminated, Code)
  else if ServiceExisted then   // what Exit in the app does; it needs no administrator
    Exec(ExpandConstant('{sys}\sc.exe'), 'control MyDesk 200', '', SW_HIDE, ewWaitUntilTerminated, Code);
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
var
  Code: Integer;
begin
  if CurUninstallStep = usUninstall then
  begin
    // Administrator was chosen in Settings: only an administrator can remove that part
    if ServiceKeyExists() and not IsAdminInstallMode then
      if not ShellExec('runas', ExpandConstant('{app}\{#AppExe}'), '-service uninstall', '', SW_HIDE, ewWaitUntilTerminated, Code) or (Code <> 0) then
      begin
        SuppressibleMsgBox('MyDesk was not removed: it runs as Administrator on this PC, and Windows did not get your approval to change that.', mbError, MB_OK, IDOK);
        Abort;
      end;
    RegDeleteValue(HKCU, 'Software\Microsoft\Windows\CurrentVersion\Run', '{#AppName}');
    RegDeleteValue(HKCU, 'Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run', '{#AppName}');
  end;
end;
