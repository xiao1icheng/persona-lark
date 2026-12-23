# Author: xiaolicheng
# Persona Lark — Safe Windows Uninstaller (Preserves User Config, Secrets & Delivery WAL)

param(
    [string]$InstallDir = (Split-Path -Parent $MyInvocation.MyCommand.Path)
)

$ErrorActionPreference = "Continue"
$exePath = Join-Path $InstallDir "persona-lark.exe"
if (-not (Test-Path $exePath)) {
    $exePath = Join-Path $InstallDir "persona-lark-studio.exe"
}

Write-Host "[1/4] 停止并移除开机后台桥接服务..."
if (Test-Path $exePath) {
    & $exePath service uninstall | Out-Null
} else {
    schtasks /End /TN PersonaLarkStudioBridge 2>$null | Out-Null
    schtasks /Delete /TN PersonaLarkStudioBridge /F 2>$null | Out-Null
    schtasks /End /TN PersonaLarkStudioAPI 2>$null | Out-Null
    schtasks /Delete /TN PersonaLarkStudioAPI /F 2>$null | Out-Null
}
Get-Process -Name "persona-lark","persona-lark-studio" -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue

Write-Host "[2/4] 清理桌面与开始菜单快捷方式..."
foreach ($lnk in @("Persona Lark.lnk", "Persona Lark Studio.lnk")) {
    $desktopLink = Join-Path ([Environment]::GetFolderPath("Desktop")) $lnk
    if (Test-Path $desktopLink) { Remove-Item -Force $desktopLink }
}
foreach ($sm in @("Persona Lark", "Persona Lark Studio")) {
    $startMenuDir = Join-Path $env:APPDATA "Microsoft\Windows\Start Menu\Programs\$sm"
    if (Test-Path $startMenuDir) { Remove-Item -Recurse -Force $startMenuDir }
}

Write-Host "[3/4] 从用户 PATH 中移除安装目录..."
$curPath = [Environment]::GetEnvironmentVariable("Path", "User")
if ($curPath) {
    $filtered = ($curPath.Split(";") | Where-Object { $_ -and $_.Trim() -ne "" -and $_.TrimEnd("\") -ne $InstallDir.TrimEnd("\") }) -join ";"
    [Environment]::SetEnvironmentVariable("Path", $filtered, "User")
}

Write-Host "[4/4] 清理程序文件（严格保留个人配置与日志目录）..."
foreach ($f in @("persona-lark.exe", "persona-lark-studio.exe", "PersonaLark-Panel.ps1", "PersonaLark-Panel.vbs", "LarkStudio-Panel.ps1", "LarkStudio-Panel.vbs", "Start-Background-Services.bat", "Start-Studio.bat", "Start-Standalone-Bridge.bat", "README-Windows.txt")) {
    $p = Join-Path $InstallDir $f
    if (Test-Path $p) { Remove-Item -Force $p }
}
$tplDir = Join-Path $InstallDir "templates"
if (Test-Path $tplDir) { Remove-Item -Recurse -Force $tplDir }

Write-Host ""
Write-Host "卸载完成！您的个人配置、DPAPI 密钥与投递审计 WAL 已完整保留在用户目录下（.persona-lark / .persona-lark-studio）。"
Write-Host "如需彻底抹除个人数据，请手动删除上述目录。"
