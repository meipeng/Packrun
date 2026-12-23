<script setup lang="ts">
import { nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { Back, Connection, SwitchButton } from '@element-plus/icons-vue'
import '@xterm/xterm/css/xterm.css'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import { serverApi, terminalWSUrl, type Server } from '@/api'

const route = useRoute()
const router = useRouter()
const id = Number(route.params.id)

const server = ref<Server | null>(null)
const status = ref<'connecting' | 'connected' | 'closed' | 'error'>('connecting')
const statusText = ref('正在连接…')
const otpInput = ref('')
const otpVisible = ref(false)
const otpSubmitting = ref(false)

const termHost = ref<HTMLDivElement | null>(null)
let term: Terminal | null = null
let fitAddon: FitAddon | null = null
let ws: WebSocket | null = null
let resizeObserver: ResizeObserver | null = null
let disposed = false

async function loadServer() {
  try {
    server.value = await serverApi.get(id)
  } catch (e: any) {
    ElMessage.error(e.message)
    router.push('/servers')
  }
}

// prod 服务器要求动态口令后再建立 WS（服务端 verifyStepUpOTP 复用 1428 语义）
function needOTP(): boolean {
  return server.value?.env === 'prod'
}

function connect(otp?: string) {
  if (disposed) return
  // 丢弃旧连接：摘掉回调，避免旧 socket 迟到的 close/error 覆盖新连接的状态
  const prev = ws
  ws = null
  if (prev) {
    prev.onopen = prev.onmessage = prev.onerror = prev.onclose = null
    if (prev.readyState === WebSocket.OPEN || prev.readyState === WebSocket.CONNECTING) prev.close()
  }
  status.value = 'connecting'
  statusText.value = needOTP() && otp ? '口令校验中…' : '正在连接…'
  let socket: WebSocket
  try {
    socket = new WebSocket(terminalWSUrl(id, otp))
  } catch (e: any) {
    status.value = 'error'
    statusText.value = '无法建立连接：' + (e?.message || '未知错误')
    return
  }
  ws = socket
  socket.binaryType = 'arraybuffer'

  socket.onopen = () => {
    if (ws !== socket) return
    status.value = 'connected'
    statusText.value = '已连接'
    term?.focus()
    // 连接后按实际容器尺寸同步一次终端大小
    sendResize()
  }

  socket.onmessage = (ev) => {
    if (ws !== socket) return
    if (typeof ev.data === 'string') {
      // 控制帧：JSON
      try {
        const msg = JSON.parse(ev.data) as { type?: string; reason?: string }
        if (msg.type === 'closed') {
          status.value = 'closed'
          statusText.value = msg.reason || '会话已关闭'
        }
      } catch {
        /* 忽略非 JSON 文本帧 */
      }
      return
    }
    // 二进制帧 = 终端输出
    term?.write(new Uint8Array(ev.data as ArrayBuffer))
  }

  socket.onerror = () => {
    if (ws !== socket) return
    status.value = 'error'
    // 浏览器拿不到握手失败的响应体：常见原因是登录过期、来源被拒或生产口令错误
    statusText.value = needOTP() && !otp
      ? '连接被拒绝：生产环境需要 6 位动态口令（或口令已失效）'
      : '连接失败：请检查登录状态、访问来源与网络，必要时重新登录'
  }

  socket.onclose = () => {
    if (ws !== socket) return
    ws = null
    // 握手失败会先触发 error 再触发 close：保留具体失败原因，不覆盖为泛化的「连接已断开」
    if (status.value === 'connected' || status.value === 'connecting') {
      status.value = 'closed'
      statusText.value = '连接已断开'
    }
    const color = status.value === 'error' ? '\x1b[31m' : '\x1b[33m'
    const suffix = status.value === 'closed' ? '（可点击「重新连接」）' : ''
    term?.write(`\r\n${color}── ${statusText.value}${suffix} ──\x1b[0m\r\n`)
  }
}

function sendResize() {
  if (!ws || ws.readyState !== WebSocket.OPEN || !term) return
  ws.send(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }))
}

function initTerminal() {
  if (!termHost.value) return
  term = new Terminal({
    fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace',
    fontSize: 13,
    lineHeight: 1.3,
    cursorBlink: true,
    theme: {
      background: '#0f1420',
      foreground: '#d7e0f0',
      cursor: '#4d9fff',
      selectionBackground: '#2f6bff44',
    },
    scrollback: 5000,
  })
  fitAddon = new FitAddon()
  term.loadAddon(fitAddon)
  term.open(termHost.value)
  nextTick(() => fitAddon?.fit())

  term.onData((data) => {
    if (ws && ws.readyState === WebSocket.OPEN) ws.send(new TextEncoder().encode(data))
  })

  // 容器尺寸变化 → fit → 转发 resize 帧
  resizeObserver = new ResizeObserver(() => {
    if (!fitAddon) return
    try {
      fitAddon.fit()
    } catch {
      /* 容器不可见时忽略 */
    }
    sendResize()
  })
  resizeObserver.observe(termHost.value)
}

function submitOTP() {
  if (otpInput.value.length !== 6) {
    ElMessage.warning('请输入 6 位动态口令')
    return
  }
  otpSubmitting.value = true
  connect(otpInput.value)
  // 口令校验结果由 WS onclose/onerror/onopen 反馈；关闭弹窗保留已输入口令便于重试
  setTimeout(() => {
    otpSubmitting.value = false
    otpVisible.value = false
  }, 600)
}

function reopenOTP() {
  otpInput.value = ''
  otpVisible.value = true
}

function disconnect() {
  status.value = 'closed'
  statusText.value = '已主动断开'
  ws?.close()
}

async function reconnect() {
  term?.reset()
  if (needOTP()) {
    // 动态口令一次性且按 30 秒窗口失效：重连必须重新输入，不能复用上次已消费的口令
    otpInput.value = ''
    otpVisible.value = true
    return
  }
  connect()
}

onMounted(async () => {
  await loadServer()
  initTerminal()
  if (needOTP()) {
    otpVisible.value = true
    status.value = 'closed'
    statusText.value = '待输入动态口令'
  } else {
    connect()
  }
})

onBeforeUnmount(() => {
  disposed = true
  resizeObserver?.disconnect()
  ws?.close()
  term?.dispose()
})
</script>

<template>
  <div class="terminal-page">
    <div class="term-toolbar pr-card">
      <el-button :icon="Back" link @click="router.push('/servers')">返回</el-button>
      <div class="term-title">
        <span class="name">{{ server?.name || `服务器 #${id}` }}</span>
        <el-tag v-if="server" :type="server.env === 'prod' ? 'danger' : 'info'" size="small">
          {{ server.env === 'prod' ? '生产' : server.env === 'test' ? '测试' : '开发' }}
        </el-tag>
        <span class="host pr-mono">{{ server ? `${server.username}@${server.host}:${server.port}` : '' }}</span>
      </div>
      <span class="term-status" :class="status">
        <span class="dot" />{{ statusText }}
      </span>
      <div class="term-actions">
        <el-button v-if="server?.env === 'prod' && status !== 'connected'" :icon="Connection" @click="reopenOTP">
          口令
        </el-button>
        <el-button :icon="Connection" :disabled="status === 'connected'" @click="reconnect">重新连接</el-button>
        <el-button type="danger" plain :icon="SwitchButton" :disabled="status !== 'connected'" @click="disconnect">
          断开
        </el-button>
      </div>
    </div>

    <div class="term-shell">
      <div ref="termHost" class="term-host" />
    </div>

    <el-dialog v-model="otpVisible" title="生产环境二次认证" width="360" :close-on-click-modal="false">
      <el-alert
        type="warning"
        :closable="false"
        show-icon
        title="打开生产服务器终端需要动态口令"
        description="请输入认证器 App 中的 6 位动态口令，校验通过后建立 SSH 会话。口令一次性使用：登录或上次连接已用过的口令，请等认证器刷新后再输入。"
        class="otp-alert"
      />
      <el-input
        v-model="otpInput"
        maxlength="6"
        placeholder="6 位动态口令"
        size="large"
        class="otp"
        @keyup.enter="submitOTP"
      />
      <template #footer>
        <el-button @click="otpVisible = false">取消</el-button>
        <el-button type="primary" :loading="otpSubmitting" @click="submitOTP">连接</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
.terminal-page {
  display: flex;
  flex-direction: column;
  gap: 12px;
  height: 100%;
}

.term-toolbar {
  display: flex;
  align-items: center;
  gap: 14px;
  padding: 10px 16px;
}

.term-title {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.term-title .name {
  font-weight: 600;
  font-size: 15px;
}

.term-title .host {
  color: #6b7280;
}

.term-status {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: #6b7280;
  margin-left: auto;
  white-space: nowrap;
}

.term-status .dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: #9ca3af;
}

.term-status.connected .dot {
  background: #2fa557;
}

.term-status.connecting .dot {
  background: #e6a23c;
  animation: blink 1.2s infinite;
}

.term-status.error .dot,
.term-status.closed .dot {
  background: #d64545;
}

@keyframes blink {
  50% {
    opacity: 0.35;
  }
}

.term-actions {
  display: flex;
  gap: 0;
}

.term-shell {
  flex: 1;
  min-height: 420px;
  background: #0f1420;
  border-radius: 12px;
  padding: 10px;
}

.term-host {
  width: 100%;
  height: 100%;
}

.otp-alert {
  margin-bottom: 14px;
}
</style>
