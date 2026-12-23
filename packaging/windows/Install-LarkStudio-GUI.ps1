# Author: xiaolicheng
# Persona Lark Studio — Windows Native GUI Installer Wizard (Zero External Dependencies)
# Uses built-in .NET Windows Forms on Windows 10/11; installs per-user without admin UAC.

param(
    [switch]$Silent,
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA "PersonaLarkStudio"),
    [ValidateSet("standalone", "auto_fallback")]
    [string]$Mode = "standalone",
    [switch]$InstallService = $true,
    [switch]$CreateDesktopShortcut = $true,
    [switch]$LaunchAfterInstall = $true
)

$ErrorActionPreference = "Stop"
$SourceDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$SourceExe = Join-Path $SourceDir "persona-lark-studio.exe"

if (-not (Test-Path $SourceExe)) {
    Write-Error "Missing persona-lark-studio.exe next to installer script ($SourceDir)."
    exit 1
}

function Add-UserPathEntry {
    param([string]$Dir)
    $current = [Environment]::GetEnvironmentVariable("Path", "User")
    if (-not $current) { $current = "" }
    $parts = $current.Split(";") | Where-Object { $_ -and $_.Trim() -ne "" }
    if ($parts -notcontains $Dir) {
        $next = ($parts + $Dir) -join ";"
        [Environment]::SetEnvironmentVariable("Path", $next, "User")
    }
}

function New-Shortcut {
    param(
        [string]$LinkPath,
        [string]$TargetPath,
        [string]$Arguments = "",
        [string]$WorkingDir = "",
        [string]$Description = ""
    )
    $shell = New-Object -ComObject WScript.Shell
    $sc = $shell.CreateShortcut($LinkPath)
    $sc.TargetPath = $TargetPath
    if ($Arguments) { $sc.Arguments = $Arguments }
    if ($WorkingDir) { $sc.WorkingDirectory = $WorkingDir }
    if ($Description) { $sc.Description = $Description }
    $sc.Save()
}

function Invoke-StudioInstall {
    param(
        [string]$TargetDir,
        [string]$ExecMode,
        [bool]$RegService,
        [bool]$DesktopIcon,
        [bool]$StartAfter
    )
    New-Item -ItemType Directory -Force -Path $TargetDir | Out-Null
    Copy-Item -Force $SourceExe (Join-Path $TargetDir "persona-lark-studio.exe")

    foreach ($extra in @("Uninstall-LarkStudio.ps1", "LarkStudio-Panel.ps1", "LarkStudio-Panel.vbs", "Start-Background-Services.bat", "Start-Standalone-Bridge.bat", "README-Windows.txt")) {
        $p = Join-Path $SourceDir $extra
        if (Test-Path $p) {
            Copy-Item -Force $p (Join-Path $TargetDir $extra)
        }
    }
    $tplSrc = Join-Path $SourceDir "templates"
    if (Test-Path $tplSrc) {
        $tplDst = Join-Path $TargetDir "templates"
        New-Item -ItemType Directory -Force -Path $tplDst | Out-Null
        Copy-Item -Force (Join-Path $tplSrc "*") $tplDst
    }

    Add-UserPathEntry -Dir $TargetDir

    $studioHome = Join-Path $env:USERPROFILE ".persona-lark-studio"
    New-Item -ItemType Directory -Force -Path $studioHome | Out-Null
    $cfgPath = Join-Path $studioHome "config.json"
    if (-not (Test-Path $cfgPath)) {
        $initCfg = @{
            studio_home = $studioHome
            execution   = @{
                mode      = $ExecMode
                providers = @("codex", "agy", "claude", "codebuddy")
            }
        } | ConvertTo-Json -Depth 5
        [System.IO.File]::WriteAllText($cfgPath, $initCfg, (New-Object System.Text.UTF8Encoding($false)))
    }

    $exePath = Join-Path $TargetDir "persona-lark-studio.exe"
    $panelVbs = Join-Path $TargetDir "LarkStudio-Panel.vbs"
    $wscriptExe = Join-Path $env:WINDIR "System32\wscript.exe"
    $panelArgs = "//B //NoLogo `"$panelVbs`""
    $startMenuDir = Join-Path $env:APPDATA "Microsoft\Windows\Start Menu\Programs\Persona Lark Studio"
    New-Item -ItemType Directory -Force -Path $startMenuDir | Out-Null
    New-Shortcut -LinkPath (Join-Path $startMenuDir "Persona Lark Studio.lnk") `
        -TargetPath $wscriptExe -Arguments $panelArgs -WorkingDir $TargetDir `
        -Description "打开飞书协同桌面控制面板（关窗不影响无黑窗后台服务）"
    New-Shortcut -LinkPath (Join-Path $startMenuDir "卸载 Persona Lark Studio.lnk") `
        -TargetPath "powershell.exe" `
        -Arguments "-ExecutionPolicy Bypass -File `"$(Join-Path $TargetDir 'Uninstall-LarkStudio.ps1')`"" `
        -WorkingDir $TargetDir -Description "卸载 Persona Lark Studio（保留个人配置与数据）"

    if ($DesktopIcon) {
        $desktop = [Environment]::GetFolderPath("Desktop")
        New-Shortcut -LinkPath (Join-Path $desktop "Persona Lark Studio.lnk") `
            -TargetPath $wscriptExe -Arguments $panelArgs -WorkingDir $TargetDir `
            -Description "打开飞书协同桌面控制面板（关窗不影响无黑窗后台服务）"
    }

    if ($RegService) {
        & $exePath service install --home $studioHome | Out-Null
    }

    if ($StartAfter) {
        if (Test-Path $panelVbs) {
            Start-Process -FilePath $wscriptExe -ArgumentList $panelArgs -WorkingDirectory $TargetDir
        } else {
            & $exePath service install --home $studioHome | Out-Null
        }
    }
}

if ($Silent) {
    Invoke-StudioInstall -TargetDir $InstallDir -ExecMode $Mode -RegService:$InstallService -DesktopIcon:$CreateDesktopShortcut -StartAfter:$LaunchAfterInstall
    Write-Host "Persona Lark Studio installed cleanly to $InstallDir (mode=$Mode)."
    exit 0
}

Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
[System.Windows.Forms.Application]::EnableVisualStyles()

$form = New-Object System.Windows.Forms.Form
$form.Text = "Persona Lark Studio 安装向导"
$form.Size = New-Object System.Drawing.Size(540, 420)
$form.StartPosition = "CenterScreen"
$form.FormBorderStyle = "FixedDialog"
$form.MaximizeBox = $false
$form.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 9.5)

$titleLbl = New-Object System.Windows.Forms.Label
$titleLbl.Text = "Persona Lark Studio for Windows"
$titleLbl.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 14, [System.Drawing.FontStyle]::Bold)
$titleLbl.Location = New-Object System.Drawing.Point(20, 16)
$titleLbl.Size = New-Object System.Drawing.Size(480, 30)
$form.Controls.Add($titleLbl)

$subLbl = New-Object System.Windows.Forms.Label
$subLbl.Text = "免管理员权限、零外部依赖安装。支持 Windows DPAPI 密钥加密、JobObject 进程树隔离与无黑窗后台服务。"
$subLbl.ForeColor = [System.Drawing.Color]::DimGray
$subLbl.Location = New-Object System.Drawing.Point(20, 48)
$subLbl.Size = New-Object System.Drawing.Size(490, 34)
$form.Controls.Add($subLbl)

$dirLbl = New-Object System.Windows.Forms.Label
$dirLbl.Text = "安装目录："
$dirLbl.Location = New-Object System.Drawing.Point(20, 96)
$dirLbl.Size = New-Object System.Drawing.Size(80, 24)
$form.Controls.Add($dirLbl)

$dirBox = New-Object System.Windows.Forms.TextBox
$dirBox.Text = $InstallDir
$dirBox.Location = New-Object System.Drawing.Point(100, 93)
$dirBox.Size = New-Object System.Drawing.Size(320, 26)
$form.Controls.Add($dirBox)

$browseBtn = New-Object System.Windows.Forms.Button
$browseBtn.Text = "浏览..."
$browseBtn.Location = New-Object System.Drawing.Point(428, 92)
$browseBtn.Size = New-Object System.Drawing.Size(80, 28)
$browseBtn.Add_Click({
    $dlg = New-Object System.Windows.Forms.FolderBrowserDialog
    $dlg.SelectedPath = $dirBox.Text
    if ($dlg.ShowDialog() -eq "OK") {
        $dirBox.Text = $dlg.SelectedPath
    }
})
$form.Controls.Add($browseBtn)

$modeGroup = New-Object System.Windows.Forms.GroupBox
$modeGroup.Text = "执行引擎模式"
$modeGroup.Location = New-Object System.Drawing.Point(20, 134)
$modeGroup.Size = New-Object System.Drawing.Size(488, 86)

$rbStandalone = New-Object System.Windows.Forms.RadioButton
$rbStandalone.Text = "独立轻量模式（推荐，约 30MB，零 Persona 依赖，直连 Codex 多号池 / Claude / AGY）"
$rbStandalone.Checked = $true
$rbStandalone.Location = New-Object System.Drawing.Point(14, 24)
$rbStandalone.Size = New-Object System.Drawing.Size(465, 24)
$modeGroup.Controls.Add($rbStandalone)

$rbFallback = New-Object System.Windows.Forms.RadioButton
$rbFallback.Text = "自动容灾模式（优先连接 WSL2 Persona Hub，离线自动切回独立轻量模式）"
$rbFallback.Location = New-Object System.Drawing.Point(14, 52)
$rbFallback.Size = New-Object System.Drawing.Size(465, 24)
$modeGroup.Controls.Add($rbFallback)
$form.Controls.Add($modeGroup)

$chkDesktop = New-Object System.Windows.Forms.CheckBox
$chkDesktop.Text = "创建桌面与开始菜单快捷方式，并将目录加入用户 PATH"
$chkDesktop.Checked = $true
$chkDesktop.Location = New-Object System.Drawing.Point(24, 234)
$chkDesktop.Size = New-Object System.Drawing.Size(470, 24)
$form.Controls.Add($chkDesktop)

$chkService = New-Object System.Windows.Forms.CheckBox
$chkService.Text = "注册开机无黑窗双后台服务（本地 API + 飞书桥接，关窗不停服）"
$chkService.Checked = $true
$chkService.Location = New-Object System.Drawing.Point(24, 264)
$chkService.Size = New-Object System.Drawing.Size(470, 24)
$form.Controls.Add($chkService)

$chkLaunch = New-Object System.Windows.Forms.CheckBox
$chkLaunch.Text = "安装完成后立即打开中文桌面控制面板（查看状态与配置机器人）"
$chkLaunch.Checked = $true
$chkLaunch.Location = New-Object System.Drawing.Point(24, 294)
$chkLaunch.Size = New-Object System.Drawing.Size(470, 24)
$form.Controls.Add($chkLaunch)

$statusLbl = New-Object System.Windows.Forms.Label
$statusLbl.Text = "就绪。个人数据目录位于 %USERPROFILE%\.persona-lark-studio，重装不会覆盖。"
$statusLbl.ForeColor = [System.Drawing.Color]::DarkSlateGray
$statusLbl.Location = New-Object System.Drawing.Point(20, 326)
$statusLbl.Size = New-Object System.Drawing.Size(488, 22)
$form.Controls.Add($statusLbl)

$installBtn = New-Object System.Windows.Forms.Button
$installBtn.Text = "立即安装"
$installBtn.Location = New-Object System.Drawing.Point(312, 352)
$installBtn.Size = New-Object System.Drawing.Size(96, 30)

$cancelBtn = New-Object System.Windows.Forms.Button
$cancelBtn.Text = "取消"
$cancelBtn.Location = New-Object System.Drawing.Point(416, 352)
$cancelBtn.Size = New-Object System.Drawing.Size(92, 30)
$cancelBtn.Add_Click({ $form.Close() })

$installBtn.Add_Click({
    $installBtn.Enabled = $false
    $statusLbl.Text = "正在安装文件并注册环境，请稍候..."
    $form.Refresh()
    try {
        $chosenMode = if ($rbFallback.Checked) { "auto_fallback" } else { "standalone" }
        Invoke-StudioInstall -TargetDir $dirBox.Text.Trim() `
            -ExecMode $chosenMode `
            -RegService:$chkService.Checked `
            -DesktopIcon:$chkDesktop.Checked `
            -StartAfter:$chkLaunch.Checked
        [System.Windows.Forms.MessageBox]::Show("安装成功！`n`n安装目录：$($dirBox.Text.Trim())`n配置与审计数据位于：%USERPROFILE%\.persona-lark-studio", "Persona Lark Studio", "OK", "Information") | Out-Null
        $form.Close()
    } catch {
        $installBtn.Enabled = $true
        $statusLbl.Text = "安装失败：$($_.Exception.Message)"
        [System.Windows.Forms.MessageBox]::Show("安装遇到错误：`n$($_.Exception.Message)", "安装失败", "OK", "Error") | Out-Null
    }
})

$form.Controls.Add($installBtn)
$form.Controls.Add($cancelBtn)
[void]$form.ShowDialog()
