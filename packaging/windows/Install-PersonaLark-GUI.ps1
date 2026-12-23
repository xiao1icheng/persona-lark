# Author: xiaolicheng
# Persona Lark — Windows Native GUI Installer Wizard (Zero External Dependencies)
# Uses built-in .NET Windows Forms on Windows 10/11; installs per-user without admin UAC.

param(
    [switch]$Silent,
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA "PersonaLark"),
    [ValidateSet("standalone", "auto_fallback", "persona")]
    [string]$Mode = "standalone",
    [ValidateSet("codex", "claude", "agy", "glm", "codebuddy")]
    [string]$PrimaryProvider = "codex",
    [ValidateSet("standard", "minimal", "high")]
    [string]$RolePreset = "standard",
    [switch]$InstallService = $true,
    [switch]$CreateDesktopShortcut = $true,
    [switch]$LaunchAfterInstall = $true
)

$ErrorActionPreference = "Stop"
$SourceDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$SourceExe = Join-Path $SourceDir "persona-lark.exe"
if (-not (Test-Path $SourceExe)) {
    $SourceExe = Join-Path $SourceDir "persona-lark-studio.exe"
}

if (-not (Test-Path $SourceExe)) {
    Write-Error "Missing persona-lark.exe next to installer script ($SourceDir)."
    exit 1
}

function Resolve-PersonaLarkHome {
    if ($env:PERSONA_LARK_HOME) { return $env:PERSONA_LARK_HOME }
    if ($env:PERSONA_LARK_STUDIO_HOME) { return $env:PERSONA_LARK_STUDIO_HOME }
    $canonical = Join-Path $env:USERPROFILE ".persona-lark"
    if (Test-Path $canonical) { return $canonical }
    $legacy = Join-Path $env:USERPROFILE ".persona-lark-studio"
    if ((Test-Path (Join-Path $legacy "config.json")) -or (Test-Path (Join-Path $legacy "inbox.json"))) {
        return $legacy
    }
    return $canonical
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

function Invoke-PersonaLarkInstall {
    param(
        [string]$TargetDir,
        [string]$ExecMode,
        [string]$Provider,
        [string]$Preset,
        [bool]$RegService,
        [bool]$DesktopIcon,
        [bool]$StartAfter
    )
    New-Item -ItemType Directory -Force -Path $TargetDir | Out-Null
    $exePath = Join-Path $TargetDir "persona-lark.exe"
    Copy-Item -Force $SourceExe $exePath

    foreach ($extra in @("Uninstall-PersonaLark.ps1", "PersonaLark-Panel.ps1", "PersonaLark-Panel.vbs", "Start-Background-Services.bat", "Start-Standalone-Bridge.bat", "README-Windows.txt")) {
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

    $larkHome = Resolve-PersonaLarkHome
    New-Item -ItemType Directory -Force -Path $larkHome | Out-Null

    # Persist validated execution mode, preferred AI provider, and work-role preset via the Go binary
    # (never write partial hand-crafted JSON with mismatched field names).
    $cfgExists = Test-Path (Join-Path $larkHome "config.json")
    $setupArgs = @("setup-model", "--home", $larkHome, "--exec-mode", $ExecMode, "--primary-provider", $Provider)
    if (-not $cfgExists -and $Preset) {
        $setupArgs += @("--role-preset", $Preset)
    }
    & $exePath @setupArgs | Out-Null

    $panelVbs = Join-Path $TargetDir "PersonaLark-Panel.vbs"
    $wscriptExe = Join-Path $env:WINDIR "System32\wscript.exe"
    $panelArgs = "//B //NoLogo `"$panelVbs`""
    $startMenuDir = Join-Path $env:APPDATA "Microsoft\Windows\Start Menu\Programs\Persona Lark"
    New-Item -ItemType Directory -Force -Path $startMenuDir | Out-Null
    New-Shortcut -LinkPath (Join-Path $startMenuDir "Persona Lark.lnk") `
        -TargetPath $wscriptExe -Arguments $panelArgs -WorkingDir $TargetDir `
        -Description "打开 Persona Lark 桌面管家（配置 AI 模型、飞书机器人与侧边栏）"
    New-Shortcut -LinkPath (Join-Path $startMenuDir "卸载 Persona Lark.lnk") `
        -TargetPath "powershell.exe" `
        -Arguments "-ExecutionPolicy Bypass -File `"$(Join-Path $TargetDir 'Uninstall-PersonaLark.ps1')`"" `
        -WorkingDir $TargetDir -Description "卸载 Persona Lark（保留个人配置与数据）"

    if ($DesktopIcon) {
        $desktop = [Environment]::GetFolderPath("Desktop")
        New-Shortcut -LinkPath (Join-Path $desktop "Persona Lark.lnk") `
            -TargetPath $wscriptExe -Arguments $panelArgs -WorkingDir $TargetDir `
            -Description "打开 Persona Lark 桌面管家（配置 AI 模型、飞书机器人与侧边栏）"
    }

    if ($RegService) {
        & $exePath service install --home $larkHome | Out-Null
    }

    if ($StartAfter) {
        if (Test-Path $panelVbs) {
            Start-Process -FilePath $wscriptExe -ArgumentList $panelArgs -WorkingDirectory $TargetDir
        } else {
            & $exePath service install --home $larkHome | Out-Null
        }
    }
}

if ($Silent) {
    Invoke-PersonaLarkInstall -TargetDir $InstallDir -ExecMode $Mode -Provider $PrimaryProvider -Preset $RolePreset -RegService:$InstallService -DesktopIcon:$CreateDesktopShortcut -StartAfter:$LaunchAfterInstall
    Write-Host "Persona Lark installed cleanly to $InstallDir (mode=$Mode, provider=$PrimaryProvider, preset=$RolePreset)."
    exit 0
}

Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
[System.Windows.Forms.Application]::EnableVisualStyles()

$form = New-Object System.Windows.Forms.Form
$form.Text = "Persona Lark 安装向导"
$form.Size = New-Object System.Drawing.Size(560, 520)
$form.StartPosition = "CenterScreen"
$form.FormBorderStyle = "FixedDialog"
$form.MaximizeBox = $false
$form.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 9.5)

$titleLbl = New-Object System.Windows.Forms.Label
$titleLbl.Text = "Persona Lark for Windows"
$titleLbl.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 14, [System.Drawing.FontStyle]::Bold)
$titleLbl.Location = New-Object System.Drawing.Point(20, 14)
$titleLbl.Size = New-Object System.Drawing.Size(500, 30)
$form.Controls.Add($titleLbl)

$subLbl = New-Object System.Windows.Forms.Label
$subLbl.Text = "免管理员权限安装。安装完成后将自动打开中文引导面板，带您依次完成 AI 模型配置、飞书机器人绑定与侧边栏接入。"
$subLbl.ForeColor = [System.Drawing.Color]::DimGray
$subLbl.Location = New-Object System.Drawing.Point(20, 46)
$subLbl.Size = New-Object System.Drawing.Size(512, 34)
$form.Controls.Add($subLbl)

$dirLbl = New-Object System.Windows.Forms.Label
$dirLbl.Text = "安装目录："
$dirLbl.Location = New-Object System.Drawing.Point(20, 92)
$dirLbl.Size = New-Object System.Drawing.Size(80, 24)
$form.Controls.Add($dirLbl)

$dirBox = New-Object System.Windows.Forms.TextBox
$dirBox.Text = $InstallDir
$dirBox.Location = New-Object System.Drawing.Point(100, 89)
$dirBox.Size = New-Object System.Drawing.Size(340, 26)
$form.Controls.Add($dirBox)

$browseBtn = New-Object System.Windows.Forms.Button
$browseBtn.Text = "浏览..."
$browseBtn.Location = New-Object System.Drawing.Point(448, 88)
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
$modeGroup.Text = "1. 执行引擎模式"
$modeGroup.Location = New-Object System.Drawing.Point(20, 126)
$modeGroup.Size = New-Object System.Drawing.Size(508, 82)

$rbStandalone = New-Object System.Windows.Forms.RadioButton
$rbStandalone.Text = "独立轻量模式（推荐 Windows，零 Persona 依赖，直连本地 AI 模型 / API Key）"
$rbStandalone.Checked = $true
$rbStandalone.Location = New-Object System.Drawing.Point(14, 24)
$rbStandalone.Size = New-Object System.Drawing.Size(486, 22)
$modeGroup.Controls.Add($rbStandalone)

$rbFallback = New-Object System.Windows.Forms.RadioButton
$rbFallback.Text = "自动容灾模式（优先连接 Persona Hub 动态端口，离线自动切回独立引擎）"
$rbFallback.Location = New-Object System.Drawing.Point(14, 50)
$rbFallback.Size = New-Object System.Drawing.Size(486, 22)
$modeGroup.Controls.Add($rbFallback)
$form.Controls.Add($modeGroup)

$modelGroup = New-Object System.Windows.Forms.GroupBox
$modelGroup.Text = "2. 默认 AI 模型与工作角色预设（装完可在面板填 API Key 或自定义角色）"
$modelGroup.Location = New-Object System.Drawing.Point(20, 218)
$modelGroup.Size = New-Object System.Drawing.Size(508, 102)

$provLbl = New-Object System.Windows.Forms.Label
$provLbl.Text = "首选 AI 模型："
$provLbl.Location = New-Object System.Drawing.Point(14, 28)
$provLbl.Size = New-Object System.Drawing.Size(110, 24)
$modelGroup.Controls.Add($provLbl)

$provBox = New-Object System.Windows.Forms.ComboBox
$provBox.DropDownStyle = "DropDownList"
$provBox.Location = New-Object System.Drawing.Point(128, 25)
$provBox.Size = New-Object System.Drawing.Size(362, 26)
[void]$provBox.Items.Add("Codex (OpenAI CLI / API Key)")
[void]$provBox.Items.Add("Claude (Claude Code CLI / API Key)")
[void]$provBox.Items.Add("Gemini (AGY CLI)")
[void]$provBox.Items.Add("智谱 GLM (API Key · 经 Claude Code)")
[void]$provBox.Items.Add("CodeBuddy (免费替补 CLI)")
$provBox.SelectedIndex = 0
$modelGroup.Controls.Add($provBox)

$presetLbl = New-Object System.Windows.Forms.Label
$presetLbl.Text = "工作角色规模："
$presetLbl.Location = New-Object System.Drawing.Point(14, 64)
$presetLbl.Size = New-Object System.Drawing.Size(110, 24)
$modelGroup.Controls.Add($presetLbl)

$presetBox = New-Object System.Windows.Forms.ComboBox
$presetBox.DropDownStyle = "DropDownList"
$presetBox.Location = New-Object System.Drawing.Point(128, 61)
$presetBox.Size = New-Object System.Drawing.Size(362, 26)
[void]$presetBox.Items.Add("标准研发团队（9 角色：4技术+1产品+1设计+2审核+1快手）")
[void]$presetBox.Items.Add("个人极简模式（2 角色：1技术+1快手）")
[void]$presetBox.Items.Add("高配并行团队（13 角色：6技术+1产品+1设计+3审核+1测试+1快手）")
$presetBox.SelectedIndex = 0
$modelGroup.Controls.Add($presetBox)
$form.Controls.Add($modelGroup)

$chkDesktop = New-Object System.Windows.Forms.CheckBox
$chkDesktop.Text = "创建桌面与开始菜单快捷方式，并将安装目录加入用户 PATH"
$chkDesktop.Checked = $true
$chkDesktop.Location = New-Object System.Drawing.Point(24, 330)
$chkDesktop.Size = New-Object System.Drawing.Size(490, 22)
$form.Controls.Add($chkDesktop)

$chkService = New-Object System.Windows.Forms.CheckBox
$chkService.Text = "注册开机无黑窗双后台服务（本地动态 API + 飞书桥接，关窗不停服）"
$chkService.Checked = $true
$chkService.Location = New-Object System.Drawing.Point(24, 358)
$chkService.Size = New-Object System.Drawing.Size(490, 22)
$form.Controls.Add($chkService)

$chkLaunch = New-Object System.Windows.Forms.CheckBox
$chkLaunch.Text = "安装完成后立即打开引导面板（继续填 API Key / 绑定机器人 / 打开侧边栏）"
$chkLaunch.Checked = $true
$chkLaunch.Location = New-Object System.Drawing.Point(24, 386)
$chkLaunch.Size = New-Object System.Drawing.Size(490, 22)
$form.Controls.Add($chkLaunch)

$statusLbl = New-Object System.Windows.Forms.Label
$statusLbl.Text = "就绪。个人数据目录位于 %USERPROFILE%\.persona-lark（自动兼容旧目录，重装不丢数据）。"
$statusLbl.ForeColor = [System.Drawing.Color]::DarkSlateGray
$statusLbl.Location = New-Object System.Drawing.Point(20, 418)
$statusLbl.Size = New-Object System.Drawing.Size(508, 22)
$form.Controls.Add($statusLbl)

$installBtn = New-Object System.Windows.Forms.Button
$installBtn.Text = "立即安装"
$installBtn.Location = New-Object System.Drawing.Point(332, 446)
$installBtn.Size = New-Object System.Drawing.Size(96, 30)

$cancelBtn = New-Object System.Windows.Forms.Button
$cancelBtn.Text = "取消"
$cancelBtn.Location = New-Object System.Drawing.Point(436, 446)
$cancelBtn.Size = New-Object System.Drawing.Size(92, 30)
$cancelBtn.Add_Click({ $form.Close() })

$installBtn.Add_Click({
    $installBtn.Enabled = $false
    $statusLbl.Text = "正在安装文件、初始化模型配置并注册后台服务，请稍候..."
    $form.Refresh()
    try {
        $chosenMode = if ($rbFallback.Checked) { "auto_fallback" } else { "standalone" }
        $provMap = @("codex", "claude", "agy", "glm", "codebuddy")
        $chosenProv = $provMap[$provBox.SelectedIndex]
        $presetMap = @("standard", "minimal", "high")
        $chosenPreset = $presetMap[$presetBox.SelectedIndex]

        Invoke-PersonaLarkInstall -TargetDir $dirBox.Text.Trim() `
            -ExecMode $chosenMode `
            -Provider $chosenProv `
            -Preset $chosenPreset `
            -RegService:$chkService.Checked `
            -DesktopIcon:$chkDesktop.Checked `
            -StartAfter:$chkLaunch.Checked

        $nextMsg = "安装成功！接下来在即将打开的桌面管家中按 3 步完成上手：`n`n" +
                   "第 1 步（AI 模型）：填写 API Key 或点击按钮登录 Codex / Claude CLI，也可自由增删工作角色；`n" +
                   "第 2 步（飞书机器人）：填入指挥 Bot App ID 与 Secret 并发送验收测试卡；`n" +
                   "第 3 步（控制台与侧边栏）：如本机或 WSL 已启 Persona，可直接点顶部按钮打开动态端口控制台及 Lark 左侧栏。"
        [System.Windows.Forms.MessageBox]::Show($nextMsg, "Persona Lark 安装完成", "OK", "Information") | Out-Null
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
