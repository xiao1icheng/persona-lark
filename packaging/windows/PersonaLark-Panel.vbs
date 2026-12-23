' Author: xiaolicheng
' Zero-console launcher for the Windows native Persona Lark control panel.
Set fso = CreateObject("Scripting.FileSystemObject")
dir = fso.GetParentFolderName(WScript.ScriptFullName)
ps1 = dir & "\PersonaLark-Panel.ps1"
If Not fso.FileExists(ps1) Then
  ps1 = dir & "\LarkStudio-Panel.ps1"
End If
Set sh = CreateObject("WScript.Shell")
sh.Run "powershell.exe -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -STA -File """ & ps1 & """", 0, False
