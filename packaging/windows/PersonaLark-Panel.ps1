# Author: xiaolicheng
# Persona Lark — Windows Native 3-Step Control Panel (Zero Console, Closing Window Keeps Services Running)

param(
    [string]$InstallDir = (Split-Path -Parent $MyInvocation.MyCommand.Path)
)

$ErrorActionPreference = "Stop"
$ExePath = Join-Path $InstallDir "persona-lark.exe"
if (-not (Test-Path $ExePath)) {
    $ExePath = Join-Path $InstallDir "persona-lark-studio.exe"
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

$LarkHome = Resolve-PersonaLarkHome

Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
[System.Windows.Forms.Application]::EnableVisualStyles()

if (-not (Test-Path $ExePath)) {
    [System.Windows.Forms.MessageBox]::Show("未在目录 $InstallDir 找到 persona-lark.exe，请重新安装。", "Persona Lark", "OK", "Error") | Out-Null
    exit 1
}

function Invoke-PersonaLarkCLI {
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

function Load-SavedConfig {
    $cfgPath = Join-Path $LarkHome "config.json"
    if (-not (Test-Path $cfgPath)) { return $null }
    try {
        return (Get-Content -Raw -Encoding UTF8 $cfgPath | ConvertFrom-Json)
    } catch {
        return $null
    }
}

$script:LatestSidebar = $null
$script:LatestModel   = $null
$script:InitialTabSet = $false

$form = New-Object System.Windows.Forms.Form
$form.Text = "Persona Lark · 飞书协同桌面管家"
$form.Size = New-Object System.Drawing.Size(660, 660)
$form.StartPosition = "CenterScreen"
$form.FormBorderStyle = "FixedDialog"
$form.MaximizeBox = $false
$form.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 9.5)

# Header bar with always-visible dynamic Persona & Lark Sidebar buttons
$headerLbl = New-Object System.Windows.Forms.Label
$headerLbl.Text = "Persona Lark · 飞书协同"
$headerLbl.Font = New-Object System.Drawing.Font("Microsoft YaHei UI", 14, [System.Drawing.FontStyle]::Bold)
$headerLbl.Location = New-Object System.Drawing.Point(18, 12)
$headerLbl.Size = New-Object System.Drawing.Size(270, 28)
$form.Controls.Add($headerLbl)

$personaBtn = New-Object System.Windows.Forms.Button
$personaBtn.Text = "打开 Persona 控制台"
$personaBtn.Location = New-Object System.Drawing.Point(312, 12)
$personaBtn.Size = New-Object System.Drawing.Size(156, 28)
$form.Controls.Add($personaBtn)

$larkSidebarBtn = New-Object System.Windows.Forms.Button
$larkSidebarBtn.Text = "在 Lark 打开侧边栏"
$larkSidebarBtn.Location = New-Object System.Drawing.Point(476, 12)
$larkSidebarBtn.Size = New-Object System.Drawing.Size(156, 28)
$form.Controls.Add($larkSidebarBtn)

# 3-step onboarding readiness banner
$guideLbl = New-Object System.Windows.Forms.Label
$guideLbl.Text = "上手进度检测中：① AI 模型  →  ② 飞书机器人  →  ③ 后台服务与侧边栏"
$guideLbl.ForeColor = [System.Drawing.Color]::FromArgb(32, 82, 54)
$guideLbl.Location = New-Object System.Drawing.Point(18, 46)
$guideLbl.Size = New-Object System.Drawing.Size(614, 34)
$form.Controls.Add($guideLbl)

# Main 3-tab wizard control
$tabs = New-Object System.Windows.Forms.TabControl
$tabs.Location = New-Object System.Drawing.Point(16, 84)
$tabs.Size = New-Object System.Drawing.Size(616, 486)
$form.Controls.Add($tabs)

function Add-FieldRow {
    param(
        [System.Windows.Forms.Control]$Parent,
        [int]$Y,
        [string]$Label,
        [bool]$IsSecret = $false,
        [int]$LabelW = 178,
        [int]$BoxW = 382
    )
    $lbl = New-Object System.Windows.Forms.Label
    $lbl.Text = $Label
    $lbl.Location = New-Object System.Drawing.Point(16, $Y)
    $lbl.Size = New-Object System.Drawing.Size($LabelW, 24)
    $Parent.Controls.Add($lbl)

    $tb = New-Object System.Windows.Forms.TextBox
    $tb.Location = New-Object System.Drawing.Point(($LabelW + 22), ($Y - 3))
    $tb.Size = New-Object System.Drawing.Size($BoxW, 26)
    if ($IsSecret) { $tb.UseSystemPasswordChar = $true }
    $Parent.Controls.Add($tb)
    return $tb
}

# ==================== TAB 1: AI Model & Work Roles ====================
$tabModel = New-Object System.Windows.Forms.TabPage
$tabModel.Text = "1. AI 模型与工作角色"
$tabs.Controls.Add($tabModel)

$modelStatusLbl = New-Object System.Windows.Forms.Label
$modelStatusLbl.Text = "正在检测本机 AI CLI 与账号状态..."
$modelStatusLbl.Location = New-Object System.Drawing.Point(16, 14)
$modelStatusLbl.Size = New-Object System.Drawing.Size(574, 42)
$modelStatusLbl.ForeColor = [System.Drawing.Color]::DarkSlateGray
$tabModel.Controls.Add($modelStatusLbl)

$execLbl = New-Object System.Windows.Forms.Label
$execLbl.Text = "执行引擎模式："
$execLbl.Location = New-Object System.Drawing.Point(16, 68)
$execLbl.Size = New-Object System.Drawing.Size(178, 24)
$tabModel.Controls.Add($execLbl)

$execModeBox = New-Object System.Windows.Forms.ComboBox
$execModeBox.DropDownStyle = "DropDownList"
$execModeBox.Location = New-Object System.Drawing.Point(200, 65)
$execModeBox.Size = New-Object System.Drawing.Size(382, 26)
[void]$execModeBox.Items.Add("独立轻量模式 (standalone · 推荐 Windows)")
[void]$execModeBox.Items.Add("自动容灾模式 (auto_fallback · 优先 Persona)")
[void]$execModeBox.Items.Add("严格 Persona 模式 (persona)")
$execModeBox.SelectedIndex = 0
$tabModel.Controls.Add($execModeBox)

$priLbl = New-Object System.Windows.Forms.Label
$priLbl.Text = "首选 AI 模型引擎："
$priLbl.Location = New-Object System.Drawing.Point(16, 104)
$priLbl.Size = New-Object System.Drawing.Size(178, 24)
$tabModel.Controls.Add($priLbl)

$priProvBox = New-Object System.Windows.Forms.ComboBox
$priProvBox.DropDownStyle = "DropDownList"
$priProvBox.Location = New-Object System.Drawing.Point(200, 101)
$priProvBox.Size = New-Object System.Drawing.Size(382, 26)
[void]$priProvBox.Items.Add("Codex (OpenAI)")
[void]$priProvBox.Items.Add("Claude (Anthropic)")
[void]$priProvBox.Items.Add("Gemini (AGY)")
[void]$priProvBox.Items.Add("智谱 GLM (Anthropic 兼容接口)")
[void]$priProvBox.Items.Add("CodeBuddy (免费替补)")
$priProvBox.SelectedIndex = 0
$tabModel.Controls.Add($priProvBox)

$apiKeyBox  = Add-FieldRow -Parent $tabModel -Y 140 -Label "API Key（选填 · DPAPI 加密）：" -IsSecret $true
$baseUrlBox = Add-FieldRow -Parent $tabModel -Y 176 -Label "API Base URL（选填）："
$modelNmBox = Add-FieldRow -Parent $tabModel -Y 212 -Label "指定模型名（选填）："

$priProvBox.Add_SelectedIndexChanged({
    if ($priProvBox.SelectedIndex -eq 3 -and -not $baseUrlBox.Text.Trim()) {
        $baseUrlBox.Text = "https://open.bigmodel.cn/api/anthropic"
    }
})

$rolePresetLbl = New-Object System.Windows.Forms.Label
$rolePresetLbl.Text = "工作角色团队预设："
$rolePresetLbl.Location = New-Object System.Drawing.Point(16, 250)
$rolePresetLbl.Size = New-Object System.Drawing.Size(178, 24)
$tabModel.Controls.Add($rolePresetLbl)

$rolePresetBox = New-Object System.Windows.Forms.ComboBox
$rolePresetBox.DropDownStyle = "DropDownList"
$rolePresetBox.Location = New-Object System.Drawing.Point(200, 247)
$rolePresetBox.Size = New-Object System.Drawing.Size(382, 26)
[void]$rolePresetBox.Items.Add("保持当前自定义角色配置不变")
[void]$rolePresetBox.Items.Add("标准研发（9角色：4技术+1产品+1设计+2审核+1快手）")
[void]$rolePresetBox.Items.Add("个人极简（2角色：1技术+1快手）")
[void]$rolePresetBox.Items.Add("高配并行（13角色：6技术+1产品+1设计+3审核+1测试+1快手）")
$rolePresetBox.SelectedIndex = 0
$tabModel.Controls.Add($rolePresetBox)

$saveModelBtn = New-Object System.Windows.Forms.Button
$saveModelBtn.Text = "保存模型与角色配置"
$saveModelBtn.Location = New-Object System.Drawing.Point(16, 292)
$saveModelBtn.Size = New-Object System.Drawing.Size(200, 34)
$tabModel.Controls.Add($saveModelBtn)

$scaleDevBtn = New-Object System.Windows.Forms.Button
$scaleDevBtn.Text = "+1 扩容技术角色"
$scaleDevBtn.Location = New-Object System.Drawing.Point(228, 292)
$scaleDevBtn.Size = New-Object System.Drawing.Size(172, 34)
$tabModel.Controls.Add($scaleDevBtn)

$addQaBtn = New-Object System.Windows.Forms.Button
$addQaBtn.Text = "+ 添加测试角色 @qa"
$addQaBtn.Location = New-Object System.Drawing.Point(410, 292)
$addQaBtn.Size = New-Object System.Drawing.Size(172, 34)
$tabModel.Controls.Add($addQaBtn)

$oauthHintLbl = New-Object System.Windows.Forms.Label
$oauthHintLbl.Text = "若不填 API Key，也可点下方按钮通过官方 CLI 浏览器登录（需先安装对应 CLI）："
$oauthHintLbl.ForeColor = [System.Drawing.Color]::DimGray
$oauthHintLbl.Location = New-Object System.Drawing.Point(16, 342)
$oauthHintLbl.Size = New-Object System.Drawing.Size(568, 22)
$tabModel.Controls.Add($oauthHintLbl)

$loginCodexBtn = New-Object System.Windows.Forms.Button
$loginCodexBtn.Text = "登录 Codex CLI"
$loginCodexBtn.Location = New-Object System.Drawing.Point(16, 370)
$loginCodexBtn.Size = New-Object System.Drawing.Size(176, 30)
$tabModel.Controls.Add($loginCodexBtn)

$loginClaudeBtn = New-Object System.Windows.Forms.Button
$loginClaudeBtn.Text = "登录 Claude Code CLI"
$loginClaudeBtn.Location = New-Object System.Drawing.Point(204, 370)
$loginClaudeBtn.Size = New-Object System.Drawing.Size(184, 30)
$tabModel.Controls.Add($loginClaudeBtn)

$cliGuideBtn = New-Object System.Windows.Forms.Button
$cliGuideBtn.Text = "查看 CLI 安装命令"
$cliGuideBtn.Location = New-Object System.Drawing.Point(400, 370)
$cliGuideBtn.Size = New-Object System.Drawing.Size(182, 30)
$tabModel.Controls.Add($cliGuideBtn)

$roleSummaryLbl = New-Object System.Windows.Forms.Label
$roleSummaryLbl.Text = "自定义角色提示：新增的角色（如 @dev5 / @qa）在飞书里直接发 /dev5 或 /qa 即可派活。"
$roleSummaryLbl.ForeColor = [System.Drawing.Color]::FromArgb(45, 95, 65)
$roleSummaryLbl.Location = New-Object System.Drawing.Point(16, 412)
$roleSummaryLbl.Size = New-Object System.Drawing.Size(568, 36)
$tabModel.Controls.Add($roleSummaryLbl)

# ==================== TAB 2: Bind Feishu / Lark Bot ====================
$tabBot = New-Object System.Windows.Forms.TabPage
$tabBot.Text = "2. 绑定飞书机器人"
$tabs.Controls.Add($tabBot)

$botTipLbl = New-Object System.Windows.Forms.Label
$botTipLbl.Text = "单 Bot 即可跑通全部指令（日报 Bot 可先留空）。所有密钥均由 Windows DPAPI 加密入库，绝不明文保存。"
$botTipLbl.ForeColor = [System.Drawing.Color]::DimGray
$botTipLbl.Location = New-Object System.Drawing.Point(16, 16)
$botTipLbl.Size = New-Object System.Drawing.Size(570, 34)
$tabBot.Controls.Add($botTipLbl)

$domLbl = New-Object System.Windows.Forms.Label
$domLbl.Text = "飞书 / Lark 平台："
$domLbl.Location = New-Object System.Drawing.Point(16, 62)
$domLbl.Size = New-Object System.Drawing.Size(178, 24)
$tabBot.Controls.Add($domLbl)

$domBox = New-Object System.Windows.Forms.ComboBox
$domBox.DropDownStyle = "DropDownList"
$domBox.Location = New-Object System.Drawing.Point(200, 59)
$domBox.Size = New-Object System.Drawing.Size(382, 26)
[void]$domBox.Items.Add("Lark 国际版 (larksuite.com)")
[void]$domBox.Items.Add("飞书国内版 (feishu.cn)")
$domBox.SelectedIndex = 0
$tabBot.Controls.Add($domBox)

$cmdAppBox = Add-FieldRow -Parent $tabBot -Y 100 -Label "指挥 Bot App ID（必填）："
$cmdSecBox = Add-FieldRow -Parent $tabBot -Y 138 -Label "指挥 Bot Secret（留空不变）：" -IsSecret $true
$ownerBox  = Add-FieldRow -Parent $tabBot -Y 176 -Label "你的飞书 Open ID（选填）："
$digAppBox = Add-FieldRow -Parent $tabBot -Y 214 -Label "日报 Bot App ID（选填）："
$digSecBox = Add-FieldRow -Parent $tabBot -Y 252 -Label "日报 Bot Secret（选填）：" -IsSecret $true

$saveBotBtn = New-Object System.Windows.Forms.Button
$saveBotBtn.Text = "校验凭据并保存配置（自动启动后台）"
$saveBotBtn.Location = New-Object System.Drawing.Point(16, 304)
$saveBotBtn.Size = New-Object System.Drawing.Size(320, 34)
$tabBot.Controls.Add($saveBotBtn)

$testCardBtn = New-Object System.Windows.Forms.Button
$testCardBtn.Text = "发送飞书验收测试卡"
$testCardBtn.Location = New-Object System.Drawing.Point(348, 304)
$testCardBtn.Size = New-Object System.Drawing.Size(234, 34)
$tabBot.Controls.Add($testCardBtn)

# ==================== TAB 3: Background Services & Sidebar ====================
$tabSvc = New-Object System.Windows.Forms.TabPage
$tabSvc.Text = "3. 后台服务与侧边栏"
$tabs.Controls.Add($tabSvc)

$svcGroup = New-Object System.Windows.Forms.GroupBox
$svcGroup.Text = "无黑窗开机后台服务（关窗不中断）"
$svcGroup.Location = New-Object System.Drawing.Point(14, 14)
$svcGroup.Size = New-Object System.Drawing.Size(578, 148)
$tabSvc.Controls.Add($svcGroup)

$apiStatusLbl = New-Object System.Windows.Forms.Label
$apiStatusLbl.Text = "本地 API 后台（端口动态防冲突）：检测中..."
$apiStatusLbl.Location = New-Object System.Drawing.Point(14, 28)
$apiStatusLbl.Size = New-Object System.Drawing.Size(548, 24)
$svcGroup.Controls.Add($apiStatusLbl)

$bridgeStatusLbl = New-Object System.Windows.Forms.Label
$bridgeStatusLbl.Text = "飞书桥接引擎（Bridge）：检测中..."
$bridgeStatusLbl.Location = New-Object System.Drawing.Point(14, 56)
$bridgeStatusLbl.Size = New-Object System.Drawing.Size(548, 24)
$svcGroup.Controls.Add($bridgeStatusLbl)

$startBtn = New-Object System.Windows.Forms.Button
$startBtn.Text = "启动 / 重启后台"
$startBtn.Location = New-Object System.Drawing.Point(14, 96)
$startBtn.Size = New-Object System.Drawing.Size(134, 32)
$svcGroup.Controls.Add($startBtn)

$stopBtn = New-Object System.Windows.Forms.Button
$stopBtn.Text = "停止后台"
$stopBtn.Location = New-Object System.Drawing.Point(156, 96)
$stopBtn.Size = New-Object System.Drawing.Size(96, 32)
$svcGroup.Controls.Add($stopBtn)

$doctorBtn = New-Object System.Windows.Forms.Button
$doctorBtn.Text = "8 项健康体检"
$doctorBtn.Location = New-Object System.Drawing.Point(260, 96)
$doctorBtn.Size = New-Object System.Drawing.Size(116, 32)
$svcGroup.Controls.Add($doctorBtn)

$logsBtn = New-Object System.Windows.Forms.Button
$logsBtn.Text = "打开日志目录"
$logsBtn.Location = New-Object System.Drawing.Point(384, 96)
$logsBtn.Size = New-Object System.Drawing.Size(114, 32)
$svcGroup.Controls.Add($logsBtn)

$refreshBtn = New-Object System.Windows.Forms.Button
$refreshBtn.Text = "刷新"
$refreshBtn.Location = New-Object System.Drawing.Point(506, 96)
$refreshBtn.Size = New-Object System.Drawing.Size(58, 32)
$svcGroup.Controls.Add($refreshBtn)

$sbGroup = New-Object System.Windows.Forms.GroupBox
$sbGroup.Text = "Persona 动态控制台与 Lark 桌面客户端左侧栏"
$sbGroup.Location = New-Object System.Drawing.Point(14, 176)
$sbGroup.Size = New-Object System.Drawing.Size(578, 250)
$tabSvc.Controls.Add($sbGroup)

$hubInfoLbl = New-Object System.Windows.Forms.Label
$hubInfoLbl.Text = "正在自动探测 Persona 地址（优先读 hub.json 动态端口，绝不写死 18660）..."
$hubInfoLbl.Location = New-Object System.Drawing.Point(14, 28)
$hubInfoLbl.Size = New-Object System.Drawing.Size(548, 52)
$sbGroup.Controls.Add($hubInfoLbl)

$applinkLbl = New-Object System.Windows.Forms.Label
$applinkLbl.Text = "Lark / 飞书桌面客户端左侧栏入口链接（仅用于唤起左侧栏，切勿粘贴进 Persona 登录框）："
$applinkLbl.Location = New-Object System.Drawing.Point(14, 88)
$applinkLbl.Size = New-Object System.Drawing.Size(548, 22)
$sbGroup.Controls.Add($applinkLbl)

$applinkBox = New-Object System.Windows.Forms.TextBox
$applinkBox.ReadOnly = $true
$applinkBox.Location = New-Object System.Drawing.Point(14, 114)
$applinkBox.Size = New-Object System.Drawing.Size(548, 26)
$sbGroup.Controls.Add($applinkBox)

$setupSidebarBtn = New-Object System.Windows.Forms.Button
$setupSidebarBtn.Text = "探测端口并修复侧边栏"
$setupSidebarBtn.Location = New-Object System.Drawing.Point(14, 156)
$setupSidebarBtn.Size = New-Object System.Drawing.Size(180, 34)
$sbGroup.Controls.Add($setupSidebarBtn)

$copyPersonaLoginBtn = New-Object System.Windows.Forms.Button
$copyPersonaLoginBtn.Text = "复制 Persona 登录链接"
$copyPersonaLoginBtn.Location = New-Object System.Drawing.Point(202, 156)
$copyPersonaLoginBtn.Size = New-Object System.Drawing.Size(184, 34)
$sbGroup.Controls.Add($copyPersonaLoginBtn)

$copyLinkBtn = New-Object System.Windows.Forms.Button
$copyLinkBtn.Text = "复制 Lark 入口链接"
$copyLinkBtn.Location = New-Object System.Drawing.Point(394, 156)
$copyLinkBtn.Size = New-Object System.Drawing.Size(168, 34)
$sbGroup.Controls.Add($copyLinkBtn)

$sbTipLbl = New-Object System.Windows.Forms.Label
$sbTipLbl.Text = "提示：点顶部按钮已支持本机免密直登；若仍弹出登录页，请点「复制 Persona 登录链接」粘贴（勿贴 Lark 入口链接）。"
$sbTipLbl.ForeColor = [System.Drawing.Color]::DimGray
$sbTipLbl.Location = New-Object System.Drawing.Point(14, 200)
$sbTipLbl.Size = New-Object System.Drawing.Size(548, 38)
$sbGroup.Controls.Add($sbTipLbl)

# Footer status line
$statusLbl = New-Object System.Windows.Forms.Label
$statusLbl.Text = "数据目录：$LarkHome（关窗不停服，重装保留全部配置与密钥）"
$statusLbl.ForeColor = [System.Drawing.Color]::DimGray
$statusLbl.Location = New-Object System.Drawing.Point(18, 578)
$statusLbl.Size = New-Object System.Drawing.Size(614, 34)
$form.Controls.Add($statusLbl)

function Set-Busy([bool]$Busy, [string]$Msg) {
    foreach ($b in @($startBtn, $stopBtn, $doctorBtn, $saveBotBtn, $testCardBtn, $saveModelBtn, $scaleDevBtn, $addQaBtn, $setupSidebarBtn, $copyPersonaLoginBtn)) {
        $b.Enabled = (-not $Busy)
    }
    if ($Msg) { $statusLbl.Text = $Msg }
    $form.Refresh()
}

function Refresh-AllStatus {
    $svcRunning = $false
    $res = Invoke-PersonaLarkCLI -Arguments @("service", "status", "--home", $LarkHome, "--json") -TimeoutMs 8000
    if ($res.Code -eq 0 -and $res.Out) {
        try {
            $st = $res.Out | ConvertFrom-Json
            $liveUrl = if ($st.studio_url) { [string]$st.studio_url } else { "127.0.0.1:动态端口" }
            if ($st.studio_running) {
                $apiStatusLbl.Text = "● 本地 API 后台（$liveUrl）：运行中（PID $($st.studio_pid) · 关窗不受影响）"
                $apiStatusLbl.ForeColor = [System.Drawing.Color]::FromArgb(24, 128, 56)
                $svcRunning = $true
            } else {
                $apiStatusLbl.Text = "○ 本地 API 后台：未运行（点下方「启动 / 重启后台」立即拉起）"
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

    $modelReady = $false
    $mRes = Invoke-PersonaLarkCLI -Arguments @("setup-model", "--home", $LarkHome, "--status", "--json") -TimeoutMs 10000
    if ($mRes.Code -eq 0 -and $mRes.Out) {
        try {
            $m = $mRes.Out | ConvertFrom-Json
            $script:LatestModel = $m
            $modelReady = [bool]$m.ready
            $modelStatusLbl.Text = [string]$m.summary
            if ($modelReady) {
                $modelStatusLbl.ForeColor = [System.Drawing.Color]::FromArgb(24, 128, 56)
            } else {
                $modelStatusLbl.ForeColor = [System.Drawing.Color]::FromArgb(180, 70, 20)
            }
            $roleSummaryLbl.Text = "当前已启用 $($m.work_roles_enabled)/$($m.work_roles_count) 个工作角色；新增角色（如 @dev5 / @qa）在飞书直接发 /dev5 或 /qa 即可派活。"
        } catch {}
    }

    $sbRes = Invoke-PersonaLarkCLI -Arguments @("setup-sidebar", "--home", $LarkHome, "--status", "--json") -TimeoutMs 10000
    if ($sbRes.Code -eq 0 -and $sbRes.Out) {
        try {
            $sb = $sbRes.Out | ConvertFrom-Json
            $script:LatestSidebar = $sb
            $applinkBox.Text = [string]$sb.lark_sidebar_applink
            if ($sb.hub_online) {
                $hubInfoLbl.Text = "● Persona 基座在线：$($sb.hub_url)（来源：$($sb.hub_source)）`n点击顶部「打开 Persona 控制台」或「在 Lark 打开侧边栏」直达工作台。"
                $hubInfoLbl.ForeColor = [System.Drawing.Color]::FromArgb(24, 128, 56)
                $personaBtn.Text = "打开 Persona 控制台 ●"
            } else {
                $hubInfoLbl.Text = "○ 未检测到在线 Persona 基座（探测地址：$($sb.hub_url)）`nWindows 可直接在本面板用独立轻量模式；如需完整图形侧边栏，请先启动 Persona。"
                $hubInfoLbl.ForeColor = [System.Drawing.Color]::DimGray
                $personaBtn.Text = "打开 Persona 控制台"
            }
        } catch {}
    }

    $cfg = Load-SavedConfig
    $botReady = ($null -ne $cfg -and $cfg.command_bot -and $cfg.command_bot.enabled -and $cfg.command_bot.app_id)
    $mTag = if ($modelReady) { "① AI 模型：已就绪 ✓" } else { "① AI 模型：待配置 !" }
    $bTag = if ($botReady) { "② 飞书机器人：已绑定 ✓" } else { "② 飞书机器人：待绑定 !" }
    $sTag = if ($svcRunning) { "③ 后台服务：运行中 ✓" } else { "③ 后台服务：待启动" }
    $guideLbl.Text = "上手进度：$mTag   |   $bTag   |   $sTag"

    if (-not $script:InitialTabSet) {
        $script:InitialTabSet = $true
        if (-not $modelReady) {
            $tabs.SelectedIndex = 0
        } elseif (-not $botReady) {
            $tabs.SelectedIndex = 1
        } else {
            $tabs.SelectedIndex = 2
        }
    }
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
    if ($cfg.execution) {
        switch ([string]$cfg.execution.mode) {
            "auto_fallback" { $execModeBox.SelectedIndex = 1 }
            "persona"       { $execModeBox.SelectedIndex = 2 }
            default         { $execModeBox.SelectedIndex = 0 }
        }
        if ($cfg.execution.standalone_providers -and $cfg.execution.standalone_providers.Count -gt 0) {
            switch ([string]$cfg.execution.standalone_providers[0]) {
                "claude"    { $priProvBox.SelectedIndex = 1 }
                "agy"       { $priProvBox.SelectedIndex = 2 }
                "glm"       { $priProvBox.SelectedIndex = 3 }
                "codebuddy" { $priProvBox.SelectedIndex = 4 }
                default     { $priProvBox.SelectedIndex = 0 }
            }
        }
    }
}

$personaBtn.Add_Click({
    $sb = $script:LatestSidebar
    $url = if ($sb -and $sb.hub_url) { [string]$sb.hub_url } else { "http://127.0.0.1:18660" }
    if ($sb -and $sb.hub_online) {
        $res = Invoke-PersonaLarkCLI -Arguments @("persona-login", "--home", $LarkHome, "--target", "browser", "--open") -TimeoutMs 15000
        if ($res.Code -eq 0) {
            $statusLbl.Text = "已通过本机专属凭据免密打开 Persona 控制台。"
        } else {
            Start-Process $url
            $statusLbl.Text = "已打开 Persona 控制台；若弹出登录页请点「复制 Persona 登录链接」粘贴。"
        }
    } else {
        $ans = [System.Windows.Forms.MessageBox]::Show(
            "当前未检测到在线 Persona 基座（探测地址：$url）。`n`n· 如果您只想在 Windows 独立使用，直接在本面板配好「1. AI 模型」和「2. 飞书机器人」即可，无需安装 Persona。`n· 如果已在其他端口或 WSL 启动 Persona，点击「是」仍尝试在浏览器打开 $url。",
            "Persona 基座未在线", "YesNo", "Information")
        if ($ans -eq "Yes") { Start-Process $url }
    }
})

$larkSidebarBtn.Add_Click({
    $sb = $script:LatestSidebar
    if ($sb -and $sb.hub_online -and (Test-Path $ExePath)) {
        try {
            # Launch hidden async process via ProcessStartInfo with proper quoting for paths containing spaces.
            $psi = New-Object System.Diagnostics.ProcessStartInfo
            $psi.FileName = $ExePath
            $psi.WorkingDirectory = $InstallDir
            $psi.UseShellExecute = $false
            $psi.CreateNoWindow = $true
            $safeHome = '"' + ($LarkHome -replace '"', '\"') + '"'
            $psi.Arguments = "persona-login --home $safeHome --target lark --open"
            [void][System.Diagnostics.Process]::Start($psi)
            $statusLbl.Text = "已通过本机安全一次性通道唤起 Lark 左侧栏免密直登（零凭据经过外网）。"
            return
        } catch {}
    }
    $link = $applinkBox.Text.Trim()
    if (-not $link) {
        $link = "https://applink.larksuite.com/client/web_url/open?mode=appCenter&url=http%3A%2F%2F127.0.0.1%3A18660%2F"
    }
    Start-Process $link
    $statusLbl.Text = "已尝试唤起 Lark / 飞书桌面客户端打开侧边栏；请确保 Persona 基座已启动。"
})

$saveModelBtn.Add_Click({
    $execModes = @("standalone", "auto_fallback", "persona")
    $provList  = @("codex", "claude", "agy", "glm", "codebuddy")
    $poolProv  = @("codex", "claude", "gemini", "glm", "")
    $presets   = @("", "standard", "minimal", "high")

    $argsList = @(
        "setup-model", "--home", $LarkHome,
        "--exec-mode", $execModes[$execModeBox.SelectedIndex],
        "--primary-provider", $provList[$priProvBox.SelectedIndex]
    )
    $extraEnv = @{}
    $keyVal = $apiKeyBox.Text.Trim()
    if ($keyVal) {
        $pName = $poolProv[$priProvBox.SelectedIndex]
        if (-not $pName) {
            [System.Windows.Forms.MessageBox]::Show("CodeBuddy 使用独立 CLI 登录，无需填 API Key；如需填 API Key 请选择 Codex / Claude / 智谱 GLM。", "提示", "OK", "Warning") | Out-Null
            return
        }
        $argsList += @("--provider", $pName, "--api-key-env", "PERSONA_SETUP_MODEL_KEY")
        $extraEnv["PERSONA_SETUP_MODEL_KEY"] = $keyVal
        if ($baseUrlBox.Text.Trim()) { $argsList += @("--base-url", $baseUrlBox.Text.Trim()) }
        if ($modelNmBox.Text.Trim()) { $argsList += @("--model", $modelNmBox.Text.Trim()) }
    }
    $selPreset = $presets[$rolePresetBox.SelectedIndex]
    if ($selPreset) { $argsList += @("--role-preset", $selPreset) }

    Set-Busy $true "正在保存 AI 模型配置并写入加密保险箱..."
    $res = Invoke-PersonaLarkCLI -Arguments $argsList -ExtraEnv $extraEnv -TimeoutMs 20000
    $apiKeyBox.Text = ""
    Refresh-AllStatus
    if ($res.Code -eq 0) {
        Set-Busy $false "AI 模型与工作角色配置已保存！"
        [System.Windows.Forms.MessageBox]::Show(($res.Out.Trim() + "`n`n接下来可切到「2. 绑定飞书机器人」完成接入。"), "保存成功", "OK", "Information") | Out-Null
    } else {
        $errText = ($res.Err + "`n" + $res.Out).Trim()
        Set-Busy $false "保存模型配置失败。"
        [System.Windows.Forms.MessageBox]::Show($errText, "保存失败", "OK", "Error") | Out-Null
    }
})

$scaleDevBtn.Add_Click({
    Set-Busy $true "正在一键扩容 +1 位技术角色（自动异构配模）..."
    $res = Invoke-PersonaLarkCLI -Arguments @("setup-model", "--home", $LarkHome, "--scale-role", "dev") -TimeoutMs 15000
    Refresh-AllStatus
    Set-Busy $false "技术角色扩容完成。"
    [System.Windows.Forms.MessageBox]::Show(($res.Out + $res.Err).Trim(), "角色扩容结果", "OK", "Information") | Out-Null
})

$addQaBtn.Add_Click({
    Set-Busy $true "正在添加专职测试验收角色 @qa..."
    $res = Invoke-PersonaLarkCLI -Arguments @("setup-model", "--home", $LarkHome, "--add-template", "qa") -TimeoutMs 15000
    Refresh-AllStatus
    Set-Busy $false "测试角色 @qa 已添加。"
    [System.Windows.Forms.MessageBox]::Show(($res.Out + $res.Err).Trim(), "添加角色结果", "OK", "Information") | Out-Null
})

$loginCodexBtn.Add_Click({
    Start-Process "cmd.exe" -ArgumentList "/k codex login"
})

$loginClaudeBtn.Add_Click({
    Start-Process "cmd.exe" -ArgumentList "/k claude"
})

$cliGuideBtn.Add_Click({
    $guide = "常用 AI CLI 安装命令（任选 1 款安装即可）：`n`n" +
             "· Codex CLI：npm i -g @openai/codex   （安装后运行 codex login）`n" +
             "· Claude Code：npm i -g @anthropic-ai/claude-code   （可登录或在本页填 Claude/智谱 GLM API Key）`n" +
             "· 飞书 CLI（必填）：npm i -g @larksuite/lark-cli`n`n" +
             "提示：使用智谱 GLM 时，只需安装 Claude Code 并在本页选择「智谱 GLM」粘贴 API Key 即可。"
    [System.Windows.Forms.MessageBox]::Show($guide, "AI CLI 安装指引", "OK", "Information") | Out-Null
})

$startBtn.Add_Click({
    Set-Busy $true "正在以无黑窗方式启动并注册开机后台服务（Bridge + 本地动态 API）..."
    $res = Invoke-PersonaLarkCLI -Arguments @("service", "install", "--home", $LarkHome) -TimeoutMs 25000
    Refresh-AllStatus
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
    $res = Invoke-PersonaLarkCLI -Arguments @("service", "stop", "--home", $LarkHome) -TimeoutMs 15000
    Refresh-AllStatus
    Set-Busy $false "已停止本地后台服务（配置与数据已完整保留）。"
})

$doctorBtn.Add_Click({
    Set-Busy $true "正在运行 8 项端到端健康体检..."
    $res = Invoke-PersonaLarkCLI -Arguments @("doctor", "--home", $LarkHome) -TimeoutMs 25000
    Set-Busy $false "体检完成。"
    $body = if ($res.Out) { $res.Out.Trim() } else { $res.Err.Trim() }
    [System.Windows.Forms.MessageBox]::Show($body, "8 项系统健康体检结果", "OK", "Information") | Out-Null
})

$logsBtn.Add_Click({
    $logDir = Join-Path $LarkHome "logs"
    New-Item -ItemType Directory -Force -Path $logDir | Out-Null
    Start-Process "explorer.exe" $logDir
})

$refreshBtn.Add_Click({
    Refresh-AllStatus
    $statusLbl.Text = "状态已刷新（$(Get-Date -Format 'HH:mm:ss')）。"
})

$setupSidebarBtn.Add_Click({
    Set-Busy $true "正在动态探测 Persona 端口并同步侧边栏配置..."
    $res = Invoke-PersonaLarkCLI -Arguments @("setup-sidebar", "--home", $LarkHome) -TimeoutMs 25000
    Refresh-AllStatus
    Set-Busy $false "侧边栏探测与配置完成。"
    [System.Windows.Forms.MessageBox]::Show(($res.Out + "`n" + $res.Err).Trim(), "侧边栏配置结果", "OK", "Information") | Out-Null
})

$copyPersonaLoginBtn.Add_Click({
    Set-Busy $true "正在签发本机 Persona 专属登录链接..."
    $res = Invoke-PersonaLarkCLI -Arguments @("persona-login", "--home", $LarkHome, "--target", "copy") -TimeoutMs 15000
    Set-Busy $false ""
    $link = if ($res.Out) { $res.Out.Trim() } else { "" }
    if ($res.Code -eq 0 -and $link.StartsWith("http")) {
        [System.Windows.Forms.Clipboard]::SetText($link)
        $statusLbl.Text = "已复制本机 Persona 专属登录链接到剪贴板！"
        [System.Windows.Forms.MessageBox]::Show(
            "已复制本机 Persona 专属登录链接到剪贴板！`n`n使用方法：切回弹出「连接到 Persona」的浏览器或 Lark 左侧栏，在输入框直接粘贴并点「登录」即可（请勿粘贴 applink.larksuite.com 链接）。`n`n安全说明：不包含总钥匙，后续可在 Persona「设置 › 设备」中随时撤销。",
            "已复制登录链接", "OK", "Information") | Out-Null
    } else {
        $errText = ($res.Out + "`n" + $res.Err).Trim()
        $statusLbl.Text = "未能自动生成登录链接。"
        [System.Windows.Forms.MessageBox]::Show(
            "$errText`n`n若连接的是他人部署的远程 Persona，请在已登录设备打开「设置 › 设备 › 连接新设备 › 浏览器」点击「拷贝登录链接」。",
            "无法生成本机登录链接", "OK", "Warning") | Out-Null
    }
})

$copyLinkBtn.Add_Click({
    if ($applinkBox.Text.Trim()) {
        [System.Windows.Forms.Clipboard]::SetText($applinkBox.Text.Trim())
        $statusLbl.Text = "已复制 Lark 左侧栏入口链接（仅用于唤起左侧栏，切勿粘贴到 Persona 登录框）。"
    }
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
    $argsList = @("init", "--home", $LarkHome, "--non-interactive", "--skip-model", "--domain", $dom, "--app-id", $cmdApp, "--install-service")
    $extraEnv = @{}
    if ($cmdSec) {
        $argsList += @("--app-secret-env", "PERSONA_INIT_CMD_SECRET")
        $extraEnv["PERSONA_INIT_CMD_SECRET"] = $cmdSec
    }
    if ($owner) { $argsList += @("--owner-open-id", $owner) }
    if ($digApp) {
        $argsList += @("--digest-app-id", $digApp)
        if ($digSec) {
            $argsList += @("--digest-secret-env", "PERSONA_INIT_DIG_SECRET")
            $extraEnv["PERSONA_INIT_DIG_SECRET"] = $digSec
        }
    }

    $res = Invoke-PersonaLarkCLI -Arguments $argsList -ExtraEnv $extraEnv -TimeoutMs 35000
    $cmdSecBox.Text = ""
    $digSecBox.Text = ""
    Refresh-AllStatus
    if ($res.Code -eq 0) {
        Set-Busy $false "配置校验通过并已加密保存，无黑窗后台服务已启动！可点右侧「发送飞书验收测试卡」验通。"
        [System.Windows.Forms.MessageBox]::Show("保存成功！`n`n密钥已用 Windows DPAPI 加密入库，后台服务已无黑窗启动。`n关闭本窗口不会影响后台运行。", "配置完成", "OK", "Information") | Out-Null
    } else {
        $errText = ($res.Err + "`n" + $res.Out).Trim()
        Set-Busy $false "校验或保存失败，请根据提示检查 App ID / Secret 与网络。"
        [System.Windows.Forms.MessageBox]::Show($errText, "校验未通过", "OK", "Error") | Out-Null
    }
})

$testCardBtn.Add_Click({
    Set-Busy $true "正在向你的飞书发送 Card 2.0 验收测试卡..."
    $res = Invoke-PersonaLarkCLI -Arguments @("doctor", "--home", $LarkHome, "--test-card") -TimeoutMs 20000
    if ($res.Code -eq 0) {
        Set-Busy $false "验收测试卡已发送，请在手机或电脑飞书中查收！"
        [System.Windows.Forms.MessageBox]::Show(($res.Out.Trim()), "发送成功", "OK", "Information") | Out-Null
    } else {
        $errText = ($res.Err + "`n" + $res.Out).Trim()
        Set-Busy $false "发送测试卡失败（请确认已填写你的飞书 Open ID 并完成 Bot 绑定）。"
        [System.Windows.Forms.MessageBox]::Show($errText, "发送失败", "OK", "Warning") | Out-Null
    }
})

$timer = New-Object System.Windows.Forms.Timer
$timer.Interval = 8000
$timer.Add_Tick({ Refresh-AllStatus })
$form.Add_Shown({
    Populate-FormFromConfig
    Refresh-AllStatus
    $timer.Start()
})
$form.Add_FormClosing({
    $timer.Stop()
    $timer.Dispose()
})

[void]$form.ShowDialog()
