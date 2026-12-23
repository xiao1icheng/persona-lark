; Author: xiaolicheng
; Persona Lark Studio — Inno Setup 6 Windows Installer Script
; Compile with: iscc /DAppVersion=v2.0.2 /DSourceDir=dist\stage-win-amd64 packaging\windows\PersonaLarkStudio.iss

#ifndef AppVersion
  #define AppVersion "v2.0.2"
#endif
#ifndef SourceDir
  #define SourceDir "..\..\dist\stage-win-amd64"
#endif

[Setup]
AppId={{8D6B4F7A-9C3E-4E21-B7B2-6F1A8E34D910}
AppName=Persona Lark Studio
AppVersion={#AppVersion}
AppPublisher=Persona Lark Studio
DefaultDirName={localappdata}\PersonaLarkStudio
DefaultGroupName=Persona Lark Studio
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible arm64
OutputDir=..\..\dist
OutputBaseFilename=PersonaLarkStudio-Setup-{#AppVersion}-windows-amd64
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
DisableProgramGroupPage=yes

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "Create a desktop shortcut for Persona Lark Studio"; GroupDescription: "Shortcuts:"
Name: "autostart"; Description: "Register silent background bridge service (Windows Task Scheduler)"; GroupDescription: "Background Service:"

[Files]
Source: "{#SourceDir}\persona-lark-studio.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\LarkStudio-Panel.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\LarkStudio-Panel.vbs"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\Start-Background-Services.bat"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\Start-Standalone-Bridge.bat"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\Uninstall-LarkStudio.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\README-Windows.txt"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\templates\*"; DestDir: "{app}\templates"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\Persona Lark Studio"; Filename: "{sys}\wscript.exe"; Parameters: "//B //NoLogo ""{app}\LarkStudio-Panel.vbs"""; WorkingDir: "{app}"
Name: "{group}\Uninstall Persona Lark Studio"; Filename: "{uninstallexe}"
Name: "{autodesktop}\Persona Lark Studio"; Filename: "{sys}\wscript.exe"; Parameters: "//B //NoLogo ""{app}\LarkStudio-Panel.vbs"""; WorkingDir: "{app}"; Tasks: desktopicon

[Run]
Filename: "{app}\persona-lark-studio.exe"; Parameters: "service install"; Flags: runhidden waituntilterminated; Tasks: autostart
Filename: "{sys}\wscript.exe"; Parameters: "//B //NoLogo ""{app}\LarkStudio-Panel.vbs"""; Description: "Open Persona Lark Studio Control Panel (Zero Console)"; Flags: nowait postinstall skipifsilent

[UninstallRun]
Filename: "{app}\persona-lark-studio.exe"; Parameters: "service uninstall"; Flags: runhidden waituntilterminated; RunOnceId: "UninstallBridgeTask"
