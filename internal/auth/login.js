const title = document.querySelector('h1')
const message = document.querySelector('p')
const button = document.querySelector('button')
const qr = document.querySelector('img')
const check = document.querySelector('#check')
let pending

function render(heading, detail, action, image, connected = false) {
  title.textContent = heading
  message.textContent = detail
  qr.hidden = !image
  if (image) qr.src = 'data:image/png;base64,' + image
  else qr.removeAttribute('src')
  check.toggleAttribute('hidden', !connected)
  button.disabled = !action
  button.textContent = action || '请稍候'
}

function ready() {
  render('已连接个人空间', '同步服务已就绪，可以关闭此页面。', '重新登录', null, true)
}

async function login() {
  pending?.abort()
  const controller = pending = new AbortController()
  render('正在获取二维码', '请稍候')
  try {
    const response = await fetch('/_auth', {method: 'POST', signal: controller.signal})
    if (!response.ok) throw new Error()
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader()
    let buffer = ''
    while (true) {
      const {value, done} = await reader.read()
      if (done) throw new Error()
      const lines = (buffer + value).split('\n')
      buffer = lines.pop()
      for (const line of lines) {
        const event = JSON.parse(line)
        if (event.done) return ready()
        if (event.error === 'different personal space') {
          return render('个人空间不匹配', '请使用最初绑定的 jAccount 重新扫码。', '重新扫码')
        }
        if (event.error === 'could not save login') {
          return render('无法保存登录状态', '请检查服务端目录权限和剩余空间。', '重试')
        }
        if (!event.qr) throw new Error()
        render('扫码登录', '请使用交我办扫码，并在手机上确认。', '刷新二维码', event.qr)
      }
    }
  } catch {
    if (!controller.signal.aborted) render('登录未完成', '连接已中断或二维码已过期。', '重新扫码')
  }
}

button.onclick = login
fetch('/_auth/status').then(response => {
  if (response.ok) ready()
  else if (response.status === 401) login()
  else render('暂时无法连接云盘', '请检查服务端网络或重新登录。', '重新登录')
}).catch(() => render('无法连接服务', '请检查网络连接。', '重试'))
