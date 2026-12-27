// Author: xiaolicheng
const $ = selector => document.querySelector(selector)
const root = document.documentElement
const repo = 'https://github.com/xiao1icheng/persona-lark'
const version = 'v2.6.1'
let english = false
try { english = localStorage.getItem('pl_language') === 'en' } catch {}
const t = (zh, en) => english ? en : zh
function save(key, value) {
  try { localStorage.setItem(key, value) } catch {}
}

function syncTheme() {
  const dark = root.dataset.theme === 'dark'
  $('#theme use').setAttribute('href', dark ? '#sun' : '#moon')
  $('#theme').ariaLabel = dark ? t('切换到浅色', 'Use light theme') : t('切换到深色', 'Use dark theme')
}
$('#theme').onclick = () => {
  root.dataset.theme = root.dataset.theme === 'dark' ? 'light' : 'dark'
  save('pl_aurora_theme', root.dataset.theme)
  syncTheme()
}

function menu(open) {
  $('#links').classList.toggle('open', open)
  $('#menu').ariaExpanded = String(open)
}
$('#menu').onclick = () => {
  const open = !$('#links').classList.contains('open')
  menu(open)
  if (open) $('#links a').focus()
}
document.addEventListener('click', event => {
  if (!event.target.closest('#menu')) menu(false)
})
document.addEventListener('keydown', event => {
  if (event.key === 'Escape' && $('#links').classList.contains('open')) {
    menu(false)
    $('#menu').focus()
  }
})
$('#support').onclick = () => $('#open-source dialog').showModal()

// Keep the MP4 off the initial page load. The link also works without JavaScript.
const watch = $('#watch')
const film = $('#film')
const player = $('#film video')
const openFilm = $('#open-film')
openFilm.href = watch.href
$('#film .bili').onclick = () => player.pause()
watch.onclick = event => {
  if (!film.showModal || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return
  event.preventDefault()
  openFilm.hidden = true
  film.showModal()
  player.src = watch.href
  player.textTracks[0].mode = english ? 'showing' : 'disabled'
  player.play().catch(() => {
    // Native controls remain available if the browser requires a second tap.
    if (player.error) openFilm.hidden = false
  })
}
player.onerror = () => { openFilm.hidden = false }
film.onclick = event => {
  if (event.target === film) film.close()
}
film.onclose = () => {
  if (film.open) return
  player.pause()
  player.removeAttribute('src')
  player.load()
}

// The demo only renders local, fixed examples. No Lark or Studio requests.
function face(i) {
  const shapes = [
    '<circle r="46" fill="#ff5226"/>',
    '<rect x="-42" y="-42" width="84" height="84" rx="22" fill="#fffdf7"/><path d="M-42-7V-23Q-42-42-22-42H22Q42-42 42-22V-10L21-24L9-13L-13-22Z"/>',
    '<path d="M0-45L45 25Q49 39 32 39H-32Q-49 39-45 25Z" fill="#95b8fb"/>',
    '<rect x="-41" y="-41" width="82" height="82" rx="40" fill="#ffd456"/>'
  ]
  return `<svg class="face" viewBox="-50 -50 100 100" fill="#191a19" stroke="#191a19" stroke-width="3.5" aria-hidden="true">
    ${shapes[i]}
    <g transform="translate(0 ${i === 2 ? 9 : 0})">
      ${i === 1 || i === 2 ? '<g fill="none" stroke-width="2.8"><circle cx="-15" cy="0" r="12"/><circle cx="15" cy="0" r="12"/><path d="M-3 0H3"/></g>' : ''}
      <g class="blink" stroke="none"><ellipse cx="-15" rx="3.8" ry="8"/><ellipse cx="15" rx="3.8" ry="8"/></g>
      <path d="M-11 15Q0 28 11 15" fill="none" stroke-linecap="round"/>
    </g>
  </svg>`
}

let step = 0
function renderStory() {
  const chapters = [
    ['09:30', t('消息雷达','Message radar'), t('没 @ 你，也能看到。','No mention? Still on your radar.'),
      t('把研发组长设为重点关注人。即使他没 @ 你，雷达也能从已授权的群聊里挑出这条异常。你可以修改回复草稿，或把原话和摘要交给 Persona 总管。','Add the team lead to your watchlist. Radar can flag their bug report in an authorized chat even without a mention. Edit a suggested reply or pass the message and summary to Persona.'),
      t('交给总管排查','Hand off to Persona')],
    ['09:34', t('多角色协作','Team roles'), t('谁来查，谁来改？','Who does what?'),
      t('总管把排查拆给不同角色。测试复现了问题，开发发现导出只取了第一页，审核再检查修复方案。每个角色都能用你为它选的模型。','Persona splits up the work. QA reproduces the bug. The developer finds that the export stops after one page. A reviewer checks the fix. Each role can use a different model.'),
      t('看看修复计划','See the plan')],
    ['09:42', t('飞书审批','Plan approval'), t('人刚离开，计划来了。','Away from your desk?'),
      t('Persona 后台的待启动计划会同步到飞书。手机上就能确认启动。多题、多选或受限的桌面弹窗会引导你回原客户端处理，处理完卡片会更新。','Pending plans from background sessions appear in Lark. Approve from your phone. For multi-part questions, multiple selections and certain desktop prompts, use the original client. The card updates afterward.'),
      t('确认启动','Approve plan')],
    ['09:52', t('中途纠偏','Mid-task changes'), t('“等等，只要华东的！”','“Wait, just the East region!”'),
      t('回复导出任务的消息，或用 /steer 指定任务。排队中的任务直接更新要求，执行中的任务会中断当前回合，在原会话里按新要求继续。文档任务照常跑。','Reply in the export thread or target a task with /steer. Queued work gets updated in place. Active work stops its current turn and continues in the same session. The docs task keeps going.'),
      t('查看复测结果','Check the retest')],
    ['09:59', t('结果回传','Results'), t('对上了。咖啡也凉了。','It adds up. The coffee’s cold.'),
      t('开发把全量和筛选两组复测结果发回任务会话。你可以核对实际条数，再回复项目群。这里的数字是示例，真实结果取决于你的项目和测试。','The developer reports both test runs in the task thread. Check the counts before replying to the group. These numbers illustrate this example only.'),
      t('重新体验','Replay')]
  ]
  const visuals = [
    `<div class="radar"><i></i>${face(0)}</div>
      <div class="note"><small>${t('研发组长 · 项目群','Team lead · Project chat')}</small>
        <b>${t('列表有 128 条，<br>怎么只导出 20 条？','128 rows in the list.<br>Why export only 20?')}</b>
      </div>`,
    `<div class="team">${['@qa','@dev1','@review1'].map((name,i) =>
      `<div class="note">${face(i+1)}<b>${t(['复现问题','定位代码','复核方案'][i],['Reproduce','Debug','Review'][i])}</b><small>${name}</small></div>`).join('')}</div>`,
    `<div class="phone"><div>09:42 <b>•••</b></div><strong>Persona Lark</strong>
      <div class="plan"><b>${t('修复导出分页','Fix paginated export')}</b>
        <p>01　${t('逐页读取数据','Read every page')}</p>
        <p>02　${t('补测跨页导出','Test across pages')}</p>
        <span>${t('计划待确认','Awaiting approval')}</span>
      </div></div>`,
    `<div class="route"><code>/steer ${t('只导出华东区的数据','Export East only')}</code>
      <div>${t('开发','Dev')}<svg viewBox="0 0 300 44"><path d="M0 38H300" stroke-dasharray="4 5" opacity=".4"/><path class="draw" d="M0 38H105C150 38 150 6 195 6H300"/></svg>${t('已调整','Updated')}</div>
      <div>${t('文档','Docs')}<svg viewBox="0 0 300 44"><path class="draw" d="M0 22H300"/></svg>${t('继续','Running')}</div></div>`,
    `<div class="results"><div class="dots">${'<i></i>'.repeat(128)}</div>
      <div>${t('全量导出','All rows')}<b>128 / 128</b>${t('筛选华东','East only')}<b>41 / 41</b></div></div>`
  ]
  if (!$('#steps').children.length) {
    $('#steps').innerHTML = chapters.map((_,i) => `<button>0${i+1}</button>`).join('')
    Array.from($('#steps').children).forEach((button,i) => {
      button.onclick = () => { step = i; renderStory() }
    })
  }
  Array.from($('#steps').children).forEach((button,i) => {
    button.ariaPressed = String(step === i)
    button.ariaLabel = `0${i+1} · ${chapters[i][1]}`
  })
  const [time, topic, title, copy, next] = chapters[step]
  $('#time').textContent = time + '　/　' + topic
  $('#scene-title').textContent = title
  $('#scene-copy').textContent = copy
  $('#next span').textContent = next
  $('#scene').innerHTML = visuals[step]
}
$('#next').onclick = () => { step = (step + 1) % 5; renderStory() }

// Each panel has its own reversible change.
let panel = 'roles'
const changed = new Set()
function renderExample() {
  const on = changed.has(panel)
  const examples = {
    roles: [
      t('研发小组', 'Engineering team'),
      [[1,'@dev1','Claude'], [0,'@review1','Codex'], on ? [2,'@dev2','Gemini'] : [null,t('空缺席位','Open seat'),'+1']],
      on ? t('移除 @dev2','Remove @dev2') : t('+1 开发角色','Add a developer')
    ],
    queue: [
      t('并发上限 2','Concurrency limit · 2'),
      [[1,t('修复导出','Fix export'),t('执行中','Running')], [2,t('更新文档','Update docs'),t('执行中','Running')],
        [3,t('复测筛选','Test filters'),on ? t('暂停派发','Paused') : t('等待空位','Queued')]],
      on ? t('恢复派发','Resume dispatch') : t('暂停派发','Pause dispatch')
    ],
    pool: [
      on ? t('切到备用账号','Using backup') : t('按首选顺序使用','Preferred order'),
      [[null,t('首选账号 A','Primary A'),on ? '0%' : '100%'], [null,t('备用账号 B','Backup B'),'85%'],
        [null,t('当前使用','Active account'),on ? 'B' : 'A']],
      on ? t('模拟额度恢复','Simulate reset') : t('模拟首选额度耗尽','Exhaust primary quota')
    ],
    bridge: [
      t('按角色查看知识源','Sources by role'),
      [[null,t('当前角色','Viewing as'),on ? t('日报助手','Digest') : t('开发助手','Worker')],
        [null,t('项目周报','Weekly notes'),t('可检索','Available')],
        [null,t('代码规范','Code standards'),on ? t('未授权','No access') : t('可检索','Available')]],
      on ? t('切换到开发助手','View as worker') : t('切换到日报助手','View as digest')
    ]
  }
  const [title, rows, action] = examples[panel]
  $('#example').innerHTML = `<h3>${title}</h3>` + rows.map(([id, name, status]) =>
    `<div class="row"><b>${id === null ? '' : face(id)}${name}</b><span class="tag">${status}</span></div>`).join('')
  $('#try').textContent = action
}
document.querySelectorAll('[data-panel]').forEach(button => {
  button.onclick = () => {
    panel = button.dataset.panel
    document.querySelectorAll('[data-panel]').forEach(item => { item.ariaPressed = String(item === button) })
    renderExample()
  }
})
$('#try').onclick = () => {
  if (changed.has(panel)) changed.delete(panel)
  else changed.add(panel)
  renderExample()
}

const packages = {
  macos: [`PersonaLark-${version}-macos-arm64.dmg`, '5bd8c3a5585f6245028288fa9635f8990bb738ba20611931aa3d761e6ee43c0e'],
  'macos-amd64': [`PersonaLark-${version}-macos-amd64.dmg`, '1c46d2cdff28f9540f750676552dbf594c4c25ccee65c34b88f23f64c88bc5fd'],
  'win-setup': [`PersonaLark-Setup-${version}-windows-amd64.exe`, 'f5d0664f0d531376477fc9f6b6732807144919ae284d4cff4db1a6d925d7ea15'],
  'win-amd64': [`PersonaLark-${version}-windows-amd64.zip`, '0eff7aacb3875957b8ef08497336e28f4d2097609eba95bb6d88377d684433af'],
  'win-arm64': [`PersonaLark-${version}-windows-arm64.zip`, 'a0d457b6577e06fae8f09b59c03e2dd505ed9f5ea2498cde7ba2ccb9d914d292'],
  'linux-amd64': [`PersonaLark-${version}-linux-amd64.tar.gz`, '9541907454f035479162d9d03888d8ba6d08e14e04eb5bec9f6a1ce7d566449e'],
  'linux-arm64': [`PersonaLark-${version}-linux-arm64.tar.gz`, 'c78180125c09642b4b93e6dc9ca9d77c806b6aaf613c22eab615e75bced25e69']
}
const platform = $('#platform')
const copy = $('#copy')
let copyTimer
function renderPackage() {
  const key = platform.value
  const [file, digest] = packages[key] || []
  const isMac = key.startsWith('macos')
  const isWin = key.startsWith('win')
  const extension = key === 'ext'
  let description, command
  if (file) {
    if (isMac) {
      description = t('适用于 macOS 13 及以上。打开磁盘映像，将 Persona Lark 拖入应用程序。','Requires macOS 13 or later. Open the disk image and drag Persona Lark to Applications.')
      command = 'shasum -a 256 ' + file
    } else if (isWin) {
      description = key === 'win-setup'
        ? t('运行 Windows x64 安装程序，按向导完成配置。','Run the Windows x64 installer and follow the setup wizard.')
        : t('解压到本地目录，双击 Install-Wizard.bat 启动安装向导。','Extract the archive and double-click Install-Wizard.bat to start setup.')
      command = 'certutil -hashfile ' + file + ' SHA256'
    } else {
      description = t('校验后解压，在解压目录运行 ./install.sh。后台服务使用 systemd --user。','Verify and extract the archive. Run ./install.sh inside the extracted folder. Background services use systemd --user.')
      command = 'sha256sum ' + file
    }
  } else if (extension) {
    description = t('在 macOS 或 Linux 上，从仓库根目录编译扩展。已安装主程序的用户也可直接运行 persona-lark setup-sidebar。','Build from the repo root on macOS or Linux. If you installed the package, run persona-lark setup-sidebar instead.')
    command = 'cd extensions/lark-studio && go build -o "bin/lark-studio-$(go env GOOS)-$(go env GOARCH)" .'
  } else {
    description = t('使用 Go 1.27.4 或更高版本。在类 Unix 终端编译后，运行 ./persona-lark init 开始配置。','Build this release with Go 1.27.4 or newer in a Unix shell. Then run ./persona-lark init to get started.')
    command = `git clone --branch ${version} ${repo}.git && cd persona-lark && go build -o persona-lark ./cmd/persona-lark`
  }
  $('#instructions').textContent = description
  $('#dl-primary').href = file ? `${repo}/releases/download/${version}/${file}` :
    `${repo}/tree/${version}` + (extension ? '/extensions/lark-studio' : '')
  $('#dl-primary span').textContent = file ? t('下载 ', 'Download ') + file.slice(file.indexOf('.', file.lastIndexOf('-'))) : t('查看源码','View source')
  $('#dl-primary use').setAttribute('href', file ? '#download-icon' : '#out')
  $('#cmd-title').textContent = file ? t('校验命令','Verify download') : t('编译命令','Build command')
  $('#cmd').textContent = command
  $('#sha').textContent = digest ? 'SHA-256 · ' + digest : ''
  clearTimeout(copyTimer)
  copy.textContent = t('复制命令','Copy command')
}
platform.onchange = renderPackage
copy.onclick = async () => {
  const command = $('#cmd').textContent
  const language = english
  let copied = false
  try {
    await navigator.clipboard.writeText(command)
    copied = true
  } catch {}
  if (command !== $('#cmd').textContent || english !== language) return
  if (!copied) window.getSelection().selectAllChildren($('#cmd'))
  copy.textContent = copied ? t('已复制 ✓','Copied ✓') : t('已选中，请手动复制','Selected · Copy manually')
  clearTimeout(copyTimer)
  copyTimer = setTimeout(() => { copy.textContent = t('复制命令','Copy command') }, 2600)
}

const titleZh = document.title
const meta = $('meta[name=description]')
const descriptionZh = meta.content
function renderLanguage() {
  root.lang = t('zh-CN', 'en')
  document.title = t(titleZh, 'Persona Lark · Your AI team, right in Lark')
  meta.content = t(descriptionZh, 'Hand off bug reports, approve plans and steer local AI coding tools from Lark. Available for macOS, Windows and Linux.')
  document.querySelectorAll('[data-en]').forEach(el => {
    el.dataset.zh ??= el.textContent
    el.textContent = t(el.dataset.zh, el.dataset.en)
  })
  $('#menu').ariaLabel = t('菜单','Menu')
  $('#close').ariaLabel = t('关闭','Close')
  $('.back').ariaLabel = t('返回顶部','Back to top')
  syncTheme()
  renderStory()
  renderExample()
  renderPackage()
}
$('#lang').onclick = () => {
  english = !english
  save('pl_language', t('zh-CN','en'))
  renderLanguage()
}
renderLanguage()
