# Author: xiaolicheng
# Persona Lark Studio — Windows Native Control Panel (Zero Console, Closing Window Keeps Services Running)

param(
    [string]$InstallDir = (Split-Path -Parent $MyInvocation.MyCommand.Path)
)

$ErrorActionPreference = "Stop"
$ExePath = Join-Path $InstallDir "persona-lark-studio.exe"
$StudioHome = if ($env:PERSONA_LARK_STUDIO_HOME) { $env:PERSONA_LARK_STUDIO_HOME } else { Join-Path $env:USERPROFILE ".persona-lark-studio" }

Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
[System.Windows.Forms.Application]::EnableVisualStyles()

if (-not (Test-Path $ExePath)) {
    [System.Windows.Forms.MessageBox]::Show("未在目录 $InstallDir 找到 persona-lark-studio.exe，请重新安装。", "Persona Lark Studio", "OK", "Error") | Out-Null
    exit 1
}

function Invoke-StudioCLI {
    param(
        [string[]]$Arguments,
        [hashtable]$ExtraEnv = @{},
        [int]$TimeoutMs = 30000
    )
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $ExePath
    $psi.WorkingDirectory = $InstallDir
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.StandardOutputEncoding = [System.Text.Encoding]::UTF8
    $psi.StandardErrorEncoding = [System.Text.Encoding]::UTF8

    $quoted = @()
    foreach ($a in $Arguments) {
        if ($a -match '[\s"]') {
            $quoted += '"' + ($a -replace '"', '\"') + '"'
        } else {
            $quoted += $a
        }
    }
    $psi.Arguments = ($quoted -join " ")
    foreach ($k in $ExtraEnv.Keys) {
        $psi.EnvironmentVariables[$k] = [string]$ExtraEnv[$k]
    }

    $p = New-Object System.Diagnostics.Process
    $p.StartInfo = $psi
    [void]$p.Start()
    $outTask = $p.StandardOutput.ReadToEndAsync()
    $errTask = $p.StandardError.ReadToEndAsync()
    if (-not $p.WaitForExit($TimeoutMs)) {
        try { $p.Kill() } catch {}
        return @{ Code = -1; Out = ""; Err = "执行超时（超过 $([int]($TimeoutMs/1000)) 秒）" }
    }
    return @{
        Code = $p.ExitCode
        Out  = $outTask.Result
        Err  = $errTask.Result
    }
}

function Test-PersonaHubOnline {
    try {
        $tcp = New-Object System.Net.Sockets.TcpClient
        $ar = $tcp.BeginConnect("127.0.0.1", 18660, $null, $null)
        $ok = $ar.AsyncWaitHandle.WaitOne(300, $false)
        if ($ok -and $tcp.Connected) {
            $tcp.EndConnect($ar)
            $tcp.Close()
            return $true
        }
        $tcp.Close()
    } catch {}
    return $false
}

function Load-SavedConfig {
    $cfgPath = Join-Path $StudioHome "config.json"
    if (-not (Test-Path $cfgPath)) { return $null }
    try {
        return (Get-Content -Raw -Encoding UTF8 $cfgPath | ConvertFrom-Json)
    } catch {
        return $null
    }
}

$form = New-Object System.Windows.Forms.Form
$form.Text = "飞书协同 · Persona Lark（Windows 桌面管家）"
$form.Size = New-Object System.Drawing.Size(600, 620)
$form.StartPosition = "CenterScreen"
$form.FormBorderStyle = "FixedDialog"
$form.MaximizeBox = $false
$form.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 9.5)

# Header
$headerLbl = New-Object System.Windows.Forms.Label
$headerLbl.Text = "飞书协同 · Persona Lark"
$headerLbl.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 14, [System.Drawing.FontStyle]::Bold)
$headerLbl.Location = New-Object System.Drawing.Point(20, 14)
$headerLbl.Size = New-Object System.Drawing.Size(360, 28)
$form.Controls.Add($headerLbl)

$personaBtn = New-Object System.Windows.Forms.Button
$personaBtn.Text = "打开 Persona 基座"
$personaBtn.Location = New-Object System.Drawing.Point(430, 14)
$personaBtn.Size = New-Object System.Drawing.Size(140, 28)
$personaBtn.Visible = $false
$personaBtn.Add_Click({ Start-Process "http://127.0.0.1:18660" })
$form.Controls.Add($personaBtn)

$noticeLbl = New-Object System.Windows.Forms.Label
$noticeLbl.Text = "说明：后台服务以无黑窗方式常驻运行。点右上角 × 关闭本窗口不会中断任何服务，随时双击桌面图标可再次查看。"
$noticeLbl.ForeColor = [System.Drawing.Color]::FromArgb(45, 95, 65)
$noticeLbl.Location = New-Object System.Drawing.Point(20, 46)
$noticeLbl.Size = New-Object System.Drawing.Size(550, 34)
$form.Controls.Add($noticeLbl)

# Section 1: Background Services Status & Controls
$svcGroup = New-Object System.Windows.Forms.GroupBox
$svcGroup.Text = "1. 后台常驻服务（无黑窗 · 开机自启）"
$svcGroup.Location = New-Object System.Drawing.Point(20, 86)
$svcGroup.Size = New-Object System.Drawing.Size(550, 128)
$form.Controls.Add($svcGroup)

$apiStatusLbl = New-Object System.Windows.Forms.Label
$apiStatusLbl.Text = "本地 API 后台（127.0.0.1:18770）：检测中..."
$apiStatusLbl.Location = New-Object System.Drawing.Point(16, 26)
$apiStatusLbl.Size = New-Object System.Drawing.Size(518, 22)
$svcGroup.Controls.Add($apiStatusLbl)

$bridgeStatusLbl = New-Object System.Windows.Forms.Label
$bridgeStatusLbl.Text = "飞书桥接引擎（Bridge）：检测中..."
$bridgeStatusLbl.Location = New-Object System.Drawing.Point(16, 52)
$bridgeStatusLbl.Size = New-Object System.Drawing.Size(518, 22)
$svcGroup.Controls.Add($bridgeStatusLbl)

$startBtn = New-Object System.Windows.Forms.Button
$startBtn.Text = "启动 / 重启后台"
$startBtn.Location = New-Object System.Drawing.Point(16, 84)
$startBtn.Size = New-Object System.Drawing.Size(128, 30)
$svcGroup.Controls.Add($startBtn)

$stopBtn = New-Object System.Windows.Forms.Button
$stopBtn.Text = "停止后台"
$stopBtn.Location = New-Object System.Drawing.Point(152, 84)
$stopBtn.Size = New-Object System.Drawing.Size(96, 30)
$svcGroup.Controls.Add($stopBtn)

$doctorBtn = New-Object System.Windows.Forms.Button
$doctorBtn.Text = "运行 8 项体检"
$doctorBtn.Location = New-Object System.Drawing.Point(256, 84)
$doctorBtn.Size = New-Object System.Drawing.Size(116, 30)
$svcGroup.Controls.Add($doctorBtn)

$logsBtn = New-Object System.Windows.Forms.Button
$logsBtn.Text = "打开日志目录"
$logsBtn.Location = New-Object System.Drawing.Point(380, 84)
$logsBtn.Size = New-Object System.Drawing.Size(116, 30)
$svcGroup.Controls.Add($logsBtn)

$refreshBtn = New-Object System.Windows.Forms.Button
$refreshBtn.Text = "刷新"
$refreshBtn.Location = New-Object System.Drawing.Point(502, 84)
$refreshBtn.Size = New-Object System.Drawing.Size(36, 30)
$svcGroup.Controls.Add($refreshBtn)

# Section 2: 3-Step Feishu Bot Setup Form
$botGroup = New-Object System.Windows.Forms.GroupBox
$botGroup.Text = "2. 绑定飞书机器人（单 Bot 即可跑通，日报 Bot 可先留空 · 密钥用 DPAPI 加密）"
$botGroup.Location = New-Object System.Drawing.Point(20, 224)
$botGroup.Size = New-Object System.Drawing.Size(550, 286)
$form.Controls.Add($botGroup)

function Add-FieldRow {
    param(
        [System.Windows.Forms.GroupBox]$Parent,
        [int]$Y,
        [string]$Label,
        [bool]$IsSecret = $false,
        [string]$Placeholder = ""
    )
    $lbl = New-Object System.Windows.Forms.Label
    $lbl.Text = $Label
    $lbl.Location = New-Object System.Drawing.Point(16, $Y)
    $lbl.Size = New-Object System.Drawing.Size(172, 24)
    $Parent.Controls.Add($lbl)

    $tb = New-Object System.Windows.Forms.TextBox
    $tb.Location = New-Object System.Drawing.Point(194, ($Y - 3))
    $tb.Size = New-Object System.Drawing.Size(338, 26)
    if ($IsSecret) { $tb.UseSystemPasswordChar = $true }
    $Parent.Controls.Add($tb)
    return $tb
}

$domLbl = New-Object System.Windows.Forms.Label
$domLbl.Text = "飞书 / Lark 平台："
$domLbl.Location = New-Object System.Drawing.Point(16, 28)
$domLbl.Size = New-Object System.Drawing.Size(172, 24)
$botGroup.Controls.Add($domLbl)

$domBox = New-Object System.Windows.Forms.ComboBox
$domBox.DropDownStyle = "DropDownList"
$domBox.Location = New-Object System.Drawing.Point(194, 25)
$domBox.Size = New-Object System.Drawing.Size(338, 26)
[void]$domBox.Items.Add("Lark 国际版 (larksuite.com)")
[void]$domBox.Items.Add("飞书国内版 (feishu.cn)")
$domBox.SelectedIndex = 0
$botGroup.Controls.Add($domBox)

$cmdAppBox    = Add-FieldRow -Parent $botGroup -Y 64  -Label "指挥 Bot App ID（必填）："
$cmdSecBox    = Add-FieldRow -Parent $botGroup -Y 98  -Label "指挥 Bot Secret（留空不变）：" -IsSecret $true
$ownerBox     = Add-FieldRow -Parent $botGroup -Y 132 -Label "你的飞书 Open ID（选填）："
$digAppBox    = Add-FieldRow -Parent $botGroup -Y 166 -Label "日报 Bot App ID（选填）："
$digSecBox    = Add-FieldRow -Parent $botGroup -Y 200 -Label "日报 Bot Secret（选填）：" -IsSecret $true

$saveBotBtn = New-Object System.Windows.Forms.Button
$saveBotBtn.Text = "校验凭据并保存配置（自动启动后台）"
$saveBotBtn.Location = New-Object System.Drawing.Point(16, 240)
$saveBotBtn.Size = New-Object System.Drawing.Size(290, 32)
$botGroup.Controls.Add($saveBotBtn)

$testCardBtn = New-Object System.Windows.Forms.Button
$testCardBtn.Text = "发送飞书验收测试卡"
$testCardBtn.Location = New-Object System.Drawing.Point(318, 240)
$testCardBtn.Size = New-Object System.Drawing.Size(214, 32)
$botGroup.Controls.Add($testCardBtn)

# Footer status line
$statusLbl = New-Object System.Windows.Forms.Label
$statusLbl.Text = "数据目录：$StudioHome（重装或关窗均保留配置与日志）"
$statusLbl.ForeColor = [System.Drawing.Color]::DimGray
$statusLbl.Location = New-Object System.Drawing.Point(20, 522)
$statusLbl.Size = New-Object System.Drawing.Size(550, 44)
$form.Controls.Add($statusLbl)

function Set-Busy([bool]$Busy, [string]$Msg) {
    foreach ($b in @($startBtn, $stopBtn, $doctorBtn, $saveBotBtn, $testCardBtn)) {
        $b.Enabled = (-not $Busy)
    }
    if ($Msg) { $statusLbl.Text = $Msg }
    $form.Refresh()
}

function Refresh-ServiceStatus {
    $res = Invoke-StudioCLI -Arguments @("service", "status", "--home", $StudioHome, "--json") -TimeoutMs 8000
    if ($res.Code -eq 0 -and $res.Out) {
        try {
            $st = $res.Out | ConvertFrom-Json
            if ($st.studio_running) {
                $apiStatusLbl.Text = "● 本地 API 后台（127.0.0.1:18770）：运行中（PID $($st.studio_pid) · 关窗不受影响）"
                $apiStatusLbl.ForeColor = [System.Drawing.Color]::FromArgb(24, 128, 56)
            } else {
                $apiStatusLbl.Text = "○ 本地 API 后台（127.0.0.1:18770）：未运行（点下方「启动 / 重启后台」立即拉起）"
                $apiStatusLbl.ForeColor = [System.Drawing.Color]::FromArgb(180, 70, 20)
            }
            if ($st.bridge_running) {
                $bridgeStatusLbl.Text = "● 飞书桥接引擎（Bridge）：运行中（PID $($st.bridge_pid) · 长连接监听中）"
                $bridgeStatusLbl.ForeColor = [System.Drawing.Color]::FromArgb(24, 128, 56)
            } else {
                $bridgeStatusLbl.Text = "○ 飞书桥接引擎（Bridge）：未运行（配好指挥 Bot 后点「启动 / 重启后台」）"
                $bridgeStatusLbl.ForeColor = [System.Drawing.Color]::FromArgb(180, 70, 20)
            }
        } catch {}
    }
    $personaBtn.Visible = (Test-PersonaHubOnline)
}

function Populate-FormFromConfig {
    $cfg = Load-SavedConfig
    if ($null -eq $cfg) { return }
    if ($cfg.command_bot) {
        if ($cfg.command_bot.domain -eq "feishu.cn") { $domBox.SelectedIndex = 1 } else { $domBox.SelectedIndex = 0 }
        if ($cfg.command_bot.app_id) { $cmdAppBox.Text = [string]$cfg.command_bot.app_id }
    }
    if ($cfg.owner_open_id) { $ownerBox.Text = [string]$cfg.owner_open_id }
    if ($cfg.digest_bot -and $cfg.digest_bot.enabled -and $cfg.digest_bot.app_id) {
        $digAppBox.Text = [string]$cfg.digest_bot.app_id
    }
}

$startBtn.Add_Click({
    Set-Busy $true "正在以无黑窗方式启动并注册开机后台服务（Bridge + 本地 API）..."
    $res = Invoke-StudioCLI -Arguments @("service", "install", "--home", $StudioHome) -TimeoutMs 25000
    Refresh-ServiceStatus
    if ($res.Code -eq 0) {
        Set-Busy $false "后台服务已启动（无黑窗常驻），现在可以放心关闭本窗口。"
    } else {
        $msg = ($res.Err + "`n" + $res.Out).Trim()
        Set-Busy $false "启动后台服务失败，请查看弹窗提示。"
        [System.Windows.Forms.MessageBox]::Show($msg, "启动失败", "OK", "Warning") | Out-Null
    }
})

$stopBtn.Add_Click({
    Set-Busy $true "正在停止本地后台服务..."
    $res = Invoke-StudioCLI -Arguments @("service", "stop", "--home", $StudioHome) -TimeoutMs 15000
    Refresh-ServiceStatus
    if ($res.Code -eq 0) {
        Set-Busy $false "已停止本地后台服务（配置与数据已完整保留）。"
    } else {
        Set-Busy $false "停止后台服务时返回异常。"
    }
})

$doctorBtn.Add_Click({
    Set-Busy $true "正在运行 8 项端到端健康体检..."
    $res = Invoke-StudioCLI -Arguments @("doctor", "--home", $StudioHome) -TimeoutMs 25000
    Set-Busy $false "体检完成。"
    $body = if ($res.Out) { $res.Out.Trim() } else { $res.Err.Trim() }
    [System.Windows.Forms.MessageBox]::Show($body, "8 项系统健康体检结果", "OK", "Information") | Out-Null
})

$logsBtn.Add_Click({
    $logDir = Join-Path $StudioHome "logs"
    New-Item -ItemType Directory -Force -Path $logDir | Out-Null
    Start-Process "explorer.exe" $logDir
})

$refreshBtn.Add_Click({
    Refresh-ServiceStatus
    $statusLbl.Text = "状态已刷新（$(Get-Date -Format 'HH:mm:ss')）。"
})

$saveBotBtn.Add_Click({
    $cmdApp = $cmdAppBox.Text.Trim()
    $cmdSec = $cmdSecBox.Text.Trim()
    $owner  = $ownerBox.Text.Trim()
    $digApp = $digAppBox.Text.Trim()
    $digSec = $digSecBox.Text.Trim()
    $dom    = if ($domBox.SelectedIndex -eq 1) { "feishu.cn" } else { "larksuite.com" }

    if (-not $cmdApp) {
        [System.Windows.Forms.MessageBox]::Show("请先填写指挥 Bot App ID（形如 cli_xxxx）。", "提示", "OK", "Warning") | Out-Null
        return
    }
    if ($digApp -and ($digApp.ToLower() -eq $cmdApp.ToLower())) {
        [System.Windows.Forms.MessageBox]::Show("指挥 Bot 与日报 Bot 不能共用同一个 App ID；单 Bot 模式请将日报 Bot 留空。", "提示", "OK", "Warning") | Out-Null
        return
    }

    Set-Busy $true "正在向飞书开放平台校验凭据、写入加密保险箱并启动无黑窗后台服务..."
    $argsList = @("init", "--home", $StudioHome, "--non-interactive", "--domain", $dom, "--app-id", $cmdApp, "--install-service")
    $extraEnv = @{}
    if ($cmdSec) {
        $argsList += @("--app-secret-env", "PERSONA_INIT_CMD_SECRET")
        $extraEnv["PERSONA_INIT_CMD_SECRET"] = $cmdSec
    }
    if ($owner) {
        $argsList += @("--owner-open-id", $owner)
    }
    if ($digApp) {
        $argsList += @("--digest-app-id", $digApp)
        if ($digSec) {
            $argsList += @("--digest-secret-env", "PERSONA_INIT_DIG_SECRET")
            $extraEnv["PERSONA_INIT_DIG_SECRET"] = $digSec
        }
    }

    $res = Invoke-StudioCLI -Arguments $argsList -ExtraEnv $extraEnv -TimeoutMs 35000
    $cmdSecBox.Text = ""
    $digSecBox.Text = ""
    Refresh-ServiceStatus
    if ($res.Code -eq 0) {
        Set-Busy $false "配置校验通过并已加密保存，无黑窗后台服务已启动！现在可点右侧「发送飞书验收测试卡」或直接关闭窗口。"
        [System.Windows.Forms.MessageBox]::Show("保存成功！`n`n密钥已用 Windows DPAPI 加密入库，后台服务已无黑窗启动。`n关闭本窗口不会影响后台运行。", "配置完成", "OK", "Information") | Out-Null
    } else {
        $errText = ($res.Err + "`n" + $res.Out).Trim()
        Set-Busy $false "校验或保存失败，请根据提示检查 App ID / Secret 与网络。"
        [System.Windows.Forms.MessageBox]::Show($errText, "校验未通过", "OK", "Error") | Out-Null
    }
})

$testCardBtn.Add_Click({
    Set-Busy $true "正在向你的飞书发送 Card 2.0 验收测试卡..."
    $res = Invoke-StudioCLI -Arguments @("doctor", "--home", $StudioHome, "--test-card") -TimeoutMs 20000
    if ($res.Code -eq 0) {
        Set-Busy $false "验收测试卡已发送，请在手机或电脑飞书中查收！"
        [System.Windows.Forms.MessageBox]::Show(($res.Out.Trim()), "发送成功", "OK", "Information") | Out-Null
    } else {
        $errText = ($res.Err + "`n" + $res.Out).Trim()
        Set-Busy $false "发送测试卡失败（请确认已填写你的飞书 Open ID 并完成 Bot 绑定）。"
        [System.Windows.Forms.MessageBox]::Show($errText, "发送失败", "OK", "Warning") | Out-Null
    }
})

# Auto-refresh status every 5 seconds while the panel is open
$timer = New-Object System.Windows.Forms.Timer
$timer.Interval = 5000
$timer.Add_Tick({ Refresh-ServiceStatus })
$form.Add_Shown({
    Populate-FormFromConfig
    Refresh-ServiceStatus
    $timer.Start()
})
$form.Add_FormClosing({
    $timer.Stop()
    $timer.Dispose()
})

[void]$form.ShowDialog()
