; Author: xiaolicheng
; Persona Lark — Inno Setup 6 Windows Installer Script
; Compile with: iscc /DAppVersion=v2.5.0 /DSourceDir=dist\stage-win-amd64 packaging\windows\PersonaLark.iss

#ifndef AppVersion
  #define AppVersion "v2.5.0"
#endif
#ifndef SourceDir
  #define SourceDir "..\..\dist\stage-win-amd64"
#endif

[Setup]
AppId={{8D6B4F7A-9C3E-4E21-B7B2-6F1A8E34D910}
AppName=Persona Lark
AppVersion={#AppVersion}
AppPublisher=Persona Lark
DefaultDirName={localappdata}\PersonaLark
DefaultGroupName=Persona Lark
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible arm64
OutputDir=..\..\dist
OutputBaseFilename=PersonaLark-Setup-{#AppVersion}-windows-amd64
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
DisableProgramGroupPage=yes

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "Create a desktop shortcut for Persona Lark"; GroupDescription: "Shortcuts:"
Name: "autostart"; Description: "Register silent background bridge & API services (Windows Task Scheduler)"; GroupDescription: "Background Service:"

[Files]
Source: "{#SourceDir}\persona-lark.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\PersonaLark-Panel.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\PersonaLark-Panel.vbs"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\Start-Background-Services.bat"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\Start-Standalone-Bridge.bat"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\Uninstall-PersonaLark.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\README-Windows.txt"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\templates\*"; DestDir: "{app}\templates"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\Persona Lark"; Filename: "{sys}\wscript.exe"; Parameters: "//B //NoLogo ""{app}\PersonaLark-Panel.vbs"""; WorkingDir: "{app}"
Name: "{group}\Uninstall Persona Lark"; Filename: "{uninstallexe}"
Name: "{autodesktop}\Persona Lark"; Filename: "{sys}\wscript.exe"; Parameters: "//B //NoLogo ""{app}\PersonaLark-Panel.vbs"""; WorkingDir: "{app}"; Tasks: desktopicon

[Run]
Filename: "{app}\persona-lark.exe"; Parameters: "service install"; Flags: runhidden waituntilterminated; Tasks: autostart
Filename: "{sys}\wscript.exe"; Parameters: "//B //NoLogo ""{app}\PersonaLark-Panel.vbs"""; Description: "Open Persona Lark Control Panel (Configure AI Models, Bot & Sidebar)"; Flags: nowait postinstall skipifsilent

[UninstallRun]
Filename: "{app}\persona-lark.exe"; Parameters: "service uninstall"; Flags: runhidden waituntilterminated; RunOnceId: "UninstallBridgeTask"
