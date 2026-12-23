<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  Back,
  CaretRight,
  Delete,
  Download,
  EditPen,
  Folder,
  FolderAdd,
  FolderOpened,
  Loading,
  Refresh,
  Upload as UploadIcon,
  UploadFilled,
} from '@element-plus/icons-vue'
import { filesApi, serverApi, type FileEntry, type Server } from '@/api'

const route = useRoute()
const router = useRouter()
const id = Number(route.params.id)

const server = ref<Server | null>(null)
const path = ref('/')
const entries = ref<FileEntry[]>([])
const loading = ref(false)

interface TreeDir {
  path: string
  name: string
}

interface TreeRow extends TreeDir {
  depth: number
  hasChildren: boolean
  expanded: boolean
  loading: boolean
}

const treeBoxRef = ref<HTMLElement | null>(null)
/** 目录树子项缓存：path -> 子目录列表；undefined 表示尚未加载 */
const dirChildren = ref<Record<string, TreeDir[] | undefined>>({})
const expandedDirs = ref<Record<string, boolean>>({ '/': true })
const loadingDirs = ref<Record<string, boolean>>({})
/** 同一目录的并发加载去重（不参与渲染） */
const dirPending = new Map<string, Promise<boolean>>()

const uploadRef = ref()
const uploading = ref(false)
const uploadPct = ref(0)
const uploadName = ref('')
/** 本批上传的已完成数 / 总数（拖入多个文件时排队串行上传） */
const uploadDone = ref(0)
const uploadTotal = ref(0)
const uploadLabel = computed(() => {
  if (!uploadName.value) return ''
  if (uploadTotal.value > 1) return `${uploadName.value}（${uploadDone.value}/${uploadTotal.value}）`
  return uploadName.value
})

const otpInput = ref('')
const otpVisible = ref(false)
let otpResolve: ((otp: string) => void) | null = null
let otpReject: ((err: Error) => void) | null = null

/** 弹出生产环境动态口令框；用户取消时以「已取消」拒绝 */
function askOTP(): Promise<string> {
  otpInput.value = ''
  otpVisible.value = true
  return new Promise((resolve, reject) => {
    otpResolve = resolve
    otpReject = reject
  })
}

const editVisible = ref(false)
const editLoading = ref(false)
const editSaving = ref(false)
const editPath = ref('')
const editName = ref('')
const editContent = ref('')
const editSize = ref(0)

/** 在线编辑体积上限，与服务端 fileEditMaxBytes 保持一致 */
const EDIT_MAX_BYTES = 256 * 1024

/** 常见二进制扩展名：命中则不展示编辑按钮（服务端仍会做文本校验兜底） */
const BINARY_EXTS = new Set([
  '7z', 'apk', 'avi', 'bin', 'bmp', 'bz2', 'class', 'db', 'deb', 'dll', 'dmg', 'doc', 'docx',
  'eot', 'exe', 'flac', 'gif', 'gz', 'ico', 'img', 'iso', 'jar', 'jpeg', 'jpg', 'mkv', 'mov',
  'mp3', 'mp4', 'o', 'obj', 'odt', 'ogg', 'otf', 'pdf', 'png', 'ppt', 'pptx', 'pyc', 'rar',
  'rpm', 'so', 'sqlite', 'sqlite3', 'tar', 'ttf', 'wav', 'wasm', 'webm', 'webp', 'woff',
  'woff2', 'xls', 'xlsx', 'xz', 'zip',
])

function isEditable(item: FileEntry): boolean {
  if (item.isDir || item.size > EDIT_MAX_BYTES) return false
  const lower = item.name.toLowerCase()
  const dot = lower.lastIndexOf('.')
  if (dot <= 0) return true
  return !BINARY_EXTS.has(lower.slice(dot + 1))
}

const crumbs = computed(() => {
  const parts = path.value.split('/').filter(Boolean)
  const list = [{ name: '/', path: '/' }]
  let acc = ''
  for (const part of parts) {
    acc += '/' + part
    list.push({ name: part, path: acc })
  }
  return list
})

function sortEntries(list: FileEntry[]): FileEntry[] {
  return [...list].sort((a, b) => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1
    return a.name.localeCompare(b.name)
  })
}

function joinPath(dir: string, name: string): string {
  if (dir === '/') return '/' + name
  return dir.replace(/\/+$/, '') + '/' + name
}

function toTreeDirs(dirPath: string, list: FileEntry[]): TreeDir[] {
  return list
    .filter((item) => item.isDir)
    .sort((a, b) => a.name.localeCompare(b.name))
    .map((item) => ({ path: joinPath(dirPath, item.name), name: item.name }))
}

/** 路径的祖先链（含根与自身）：[/, /a, /a/b] */
function ancestorPaths(target: string): string[] {
  const list = ['/']
  let acc = ''
  for (const part of target.split('/').filter(Boolean)) {
    acc += '/' + part
    list.push(acc)
  }
  return list
}

/** 加载某个目录的子目录并写入树缓存；silent 用于同步选中路径时的后台补全 */
async function fetchDirChildren(dirPath: string, opts?: { silent?: boolean }): Promise<boolean> {
  if (dirChildren.value[dirPath] !== undefined) return true
  const pending = dirPending.get(dirPath)
  if (pending) return pending
  loadingDirs.value[dirPath] = true
  const task = (async () => {
    try {
      const data = await filesApi.list(id, dirPath)
      dirChildren.value[data.path] = toTreeDirs(data.path, data.entries || [])
      return true
    } catch (e: any) {
      if (!opts?.silent) ElMessage.error(e?.message || '读取目录失败')
      return false
    } finally {
      loadingDirs.value[dirPath] = false
      dirPending.delete(dirPath)
    }
  })()
  dirPending.set(dirPath, task)
  return task
}

/** 可见的树节点扁平列表：按展开状态递归展开子目录 */
const treeRows = computed<TreeRow[]>(() => {
  const rows: TreeRow[] = []
  const walk = (dir: TreeDir, depth: number) => {
    const children = dirChildren.value[dir.path]
    const expanded = !!expandedDirs.value[dir.path]
    const isLoading = !!loadingDirs.value[dir.path]
    rows.push({
      path: dir.path,
      name: dir.name,
      depth,
      hasChildren: isLoading || children === undefined || children.length > 0,
      expanded,
      loading: isLoading,
    })
    if (!expanded || !children) return
    for (const child of children) walk(child, depth + 1)
  }
  walk({ path: '/', name: '根目录' }, 0)
  return rows
})

/** 让目录树展开到目标目录并滚动到可见位置 */
async function syncTreeToPath(target: string) {
  expandedDirs.value['/'] = true
  const chain = ancestorPaths(target)
  const ancestors = chain.slice(0, -1)
  for (const dir of ancestors) expandedDirs.value[dir] = true
  await Promise.all(ancestors.map((dir) => fetchDirChildren(dir, { silent: true })))
  if (target === '/') {
    await fetchDirChildren('/', { silent: true })
  }
  await nextTick()
  treeBoxRef.value?.querySelector<HTMLElement>('.tree-row.active')?.scrollIntoView({ block: 'nearest' })
}

async function load() {
  const target = path.value
  loading.value = true
  loadingDirs.value[target] = true
  try {
    const data = await filesApi.list(id, target)
    path.value = data.path
    entries.value = sortEntries(data.entries || [])
    dirChildren.value[data.path] = toTreeDirs(data.path, data.entries || [])
    void syncTreeToPath(data.path)
  } catch (e: any) {
    ElMessage.error(e.message)
  } finally {
    loading.value = false
    loadingDirs.value[target] = false
  }
}

function enter(item: FileEntry) {
  if (!item.isDir) return
  path.value = joinPath(path.value, item.name)
  load()
}

/** 刷新当前列表并重建目录树缓存（按当前路径重新展开） */
function refresh() {
  dirChildren.value = {}
  expandedDirs.value = { '/': true }
  load()
}

function selectTreeDir(row: TreeRow) {
  if (row.path === path.value) return
  path.value = row.path
  load()
}

async function toggleTreeDir(row: TreeRow) {
  if (!row.hasChildren) return
  if (expandedDirs.value[row.path]) {
    expandedDirs.value[row.path] = false
    return
  }
  expandedDirs.value[row.path] = true
  if (dirChildren.value[row.path] === undefined) {
    const ok = await fetchDirChildren(row.path)
    if (!ok) expandedDirs.value[row.path] = false
  }
}

/** 目录被删除/重命名后清掉其子树缓存，避免残留旧节点 */
function forgetTreeSubtree(target: string) {
  const prefix = target + '/'
  for (const key of Object.keys(dirChildren.value)) {
    if (key === target || key.startsWith(prefix)) delete dirChildren.value[key]
  }
  for (const key of Object.keys(expandedDirs.value)) {
    if (key === target || key.startsWith(prefix)) delete expandedDirs.value[key]
  }
}

function fmtSize(item: FileEntry): string {
  if (item.isDir) return '—'
  const v = item.size
  if (v < 1024) return `${v} B`
  if (v < 1024 * 1024) return `${(v / 1024).toFixed(1)} KB`
  if (v < 1024 * 1024 * 1024) return `${(v / 1024 / 1024).toFixed(1)} MB`
  return `${(v / 1024 / 1024 / 1024).toFixed(2)} GB`
}

function fmtTime(iso: string): string {
  if (!iso) return '—'
  return new Date(iso).toLocaleString('zh-CN', { hour12: false })
}

function crumbClick(crumb: { path: string }) {
  path.value = crumb.path
  load()
}

// ---------- 生产环境写操作统一走 OTP 再认证 ----------

/** 需要 OTP 的写操作先确认环境，prod 则弹口令框，通过后执行 action */
function withOTP(action: (otp?: string) => Promise<void>) {
  if (server.value?.env !== 'prod') {
    void action(undefined)
    return
  }
  askOTP()
    .then((otp) => action(otp))
    .catch((e: any) => {
      if (e?.message && e.message !== '已取消') ElMessage.error(e.message)
    })
}

function submitOTP() {
  if (otpInput.value.length !== 6) {
    ElMessage.warning('请输入 6 位动态口令')
    return
  }
  const resolve = otpResolve
  otpResolve = null
  otpReject = null
  otpVisible.value = false
  resolve?.(otpInput.value)
}

function cancelOTP() {
  const reject = otpReject
  otpResolve = null
  otpReject = null
  reject?.(new Error('已取消'))
}

// ---------- 操作 ----------

function mkdir() {
  ElMessageBox.prompt('请输入新目录的绝对路径', '新建文件夹', {
    inputValue: joinPath(path.value, 'newdir'),
    inputPattern: /^\//,
    inputErrorMessage: '必须为绝对路径',
  })
    .then(({ value }) => {
      withOTP(async (otp) => {
        await filesApi.mkdir(id, value!, otp)
        ElMessage.success('目录已创建')
        load()
      })
    })
    .catch(() => undefined)
}

function rename(item: FileEntry) {
  const from = joinPath(path.value, item.name)
  ElMessageBox.prompt('请输入新的完整路径', '重命名', {
    inputValue: from,
    inputPattern: /^\//,
    inputErrorMessage: '必须为绝对路径',
  })
    .then(({ value }) => {
      const to = value!
      if (to === from) return
      withOTP(async (otp) => {
        await filesApi.rename(id, from, to, otp)
        ElMessage.success('已重命名')
        if (item.isDir) {
          forgetTreeSubtree(from)
          forgetTreeSubtree(to)
        }
        load()
      })
    })
    .catch(() => undefined)
}

function remove(item: FileEntry) {
  const target = joinPath(path.value, item.name)
  const tip = item.isDir
    ? `目录 ${target} 及其全部内容将被删除，且不可恢复。`
    : `文件 ${target} 将被删除，且不可恢复。`
  ElMessageBox.confirm(tip, '删除确认', { type: 'warning', confirmButtonText: '删除', cancelButtonText: '取消' })
    .then(() => {
      withOTP(async (otp) => {
        await filesApi.remove(id, target, item.isDir, otp)
        ElMessage.success('已删除')
        if (item.isDir) forgetTreeSubtree(target)
        load()
      })
    })
    .catch(() => undefined)
}

async function download(item: FileEntry) {
  const target = joinPath(path.value, item.name)
  try {
    const blob = await filesApi.download(id, target)
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = item.name
    a.click()
    URL.revokeObjectURL(url)
  } catch (e: any) {
    // blob 错误响应没有走通用拦截器，尽量给出可读信息
    ElMessage.error(typeof e?.message === 'string' ? e.message : '下载失败')
  }
}

async function openEdit(item: FileEntry) {
  const target = joinPath(path.value, item.name)
  editPath.value = target
  editName.value = item.name
  editContent.value = ''
  editSize.value = item.size
  editVisible.value = true
  editLoading.value = true
  try {
    const data = await filesApi.read(id, target)
    editContent.value = data.content
    editSize.value = data.size
  } catch (e: any) {
    editVisible.value = false
    ElMessage.error(e?.message || '读取文件失败')
  } finally {
    editLoading.value = false
  }
}

function saveEdit() {
  const target = editPath.value
  withOTP(async (otp) => {
    editSaving.value = true
    try {
      await filesApi.write(id, target, editContent.value, otp)
      ElMessage.success('已保存')
      editVisible.value = false
      load()
    } catch (e: any) {
      ElMessage.error(e?.message || '保存失败')
    } finally {
      editSaving.value = false
    }
  })
}

// ---------- 上传：按钮选择与拖拽共用串行队列 ----------

interface UploadTask {
  file: File
  dir: string
}

const uploadQueue: UploadTask[] = []
let uploadRunning = false

/** 排入上传队列；目标目录在入队时固定（拖拽落点即当前目录） */
function enqueueUpload(files: File[], dir: string) {
  if (!files.length) return
  for (const file of files) uploadQueue.push({ file, dir })
  uploadTotal.value += files.length
  if (!uploadRunning) void runUploadQueue()
}

function sendUpload(task: UploadTask, otp?: string) {
  const target = joinPath(task.dir, task.file.name)
  const size = task.file.size
  return filesApi.upload(id, target, task.file, {
    otp,
    onProgress: (loaded) => {
      if (size > 0) uploadPct.value = Math.min(100, Math.round((loaded / size) * 100))
    },
  })
}

async function runUploadQueue() {
  uploadRunning = true
  uploading.value = true
  let otp: string | undefined
  let okCount = 0
  let cancelled = false
  let dirty = false
  const failed: string[] = []
  try {
    while (uploadQueue.length) {
      const task = uploadQueue.shift()!
      uploadName.value = task.file.name
      uploadPct.value = 0
      uploadDone.value = uploadTotal.value - uploadQueue.length
      try {
        try {
          await sendUpload(task, otp)
        } catch (e: any) {
          if (e?.code === 1428 && !otp) {
            // 生产环境写操作要求 OTP：弹框一次，后续文件复用同一口令
            otp = await askOTP()
            uploadPct.value = 0
            await sendUpload(task, otp)
          } else {
            throw e
          }
        }
        okCount++
        dirty = true
      } catch (e: any) {
        if (e?.message === '已取消') {
          cancelled = true
          break
        }
        failed.push(`${task.file.name}（${e?.message || '上传失败'}）`)
      } finally {
        if (!cancelled) uploadDone.value += 1
      }
    }
  } finally {
    // 取消后丢弃剩余任务，避免下次上传误带旧文件
    uploadQueue.length = 0
    uploadRunning = false
    uploading.value = false
    uploadPct.value = 0
    uploadName.value = ''
    uploadTotal.value = 0
    uploadDone.value = 0
  }
  if (dirty) await load()
  if (cancelled) {
    if (okCount) ElMessage.warning(`已取消上传，已完成 ${okCount} 个文件`)
    else ElMessage.info('已取消上传')
  } else if (failed.length) {
    const names = failed.slice(0, 3).join('；')
    ElMessage.error(
      failed.length > 3
        ? `上传失败：${names} 等 ${failed.length} 个文件`
        : `上传失败：${names}`,
    )
  }
  if (okCount && !cancelled) {
    ElMessage.success(okCount === 1 ? '上传完成' : `已上传 ${okCount} 个文件`)
  }
}

function onUploadChange(file: { raw?: File }) {
  const raw = file.raw
  if (!raw) return
  enqueueUpload([raw], path.value)
  uploadRef.value?.clearFiles()
}

// ---------- 拖拽本地文件上传到当前目录 ----------

const dragActive = ref(false)
let dragDepth = 0

function dragHasFiles(e: DragEvent): boolean {
  const types = e.dataTransfer?.types
  return !!types && Array.from(types).includes('Files')
}

function onDragEnter(e: DragEvent) {
  if (!dragHasFiles(e)) return
  e.preventDefault()
  dragDepth++
  dragActive.value = true
}

function onDragOver(e: DragEvent) {
  if (!dragHasFiles(e)) return
  e.preventDefault()
  if (e.dataTransfer) e.dataTransfer.dropEffect = 'copy'
}

function onDragLeave(e: DragEvent) {
  if (!dragHasFiles(e)) return
  dragDepth = Math.max(0, dragDepth - 1)
  if (dragDepth === 0) dragActive.value = false
}

function onDrop(e: DragEvent) {
  if (!dragHasFiles(e)) return
  e.preventDefault()
  dragDepth = 0
  dragActive.value = false
  const dt = e.dataTransfer
  if (!dt) return
  const files: File[] = []
  let skippedDirs = 0
  const items = dt.items ? Array.from(dt.items) : []
  if (items.length) {
    for (const item of items) {
      if (item.kind !== 'file') continue
      const entry = typeof item.webkitGetAsEntry === 'function' ? item.webkitGetAsEntry() : null
      if (entry?.isDirectory) {
        skippedDirs++
        continue
      }
      const file = item.getAsFile()
      if (file) files.push(file)
    }
  } else {
    files.push(...Array.from(dt.files || []))
  }
  if (skippedDirs > 0) {
    ElMessage.warning(`暂不支持拖拽上传文件夹，已跳过 ${skippedDirs} 个文件夹`)
  }
  if (!files.length) return
  enqueueUpload(files, path.value)
}

/** 文件拖到拖放区外时阻止浏览器直接打开本地文件 */
function preventWindowFileDrop(e: DragEvent) {
  if (!dragHasFiles(e)) return
  e.preventDefault()
  if (e.type === 'drop') {
    dragDepth = 0
    dragActive.value = false
  }
}

onMounted(async () => {
  window.addEventListener('dragover', preventWindowFileDrop)
  window.addEventListener('drop', preventWindowFileDrop)
  try {
    server.value = await serverApi.get(id)
  } catch (e: any) {
    ElMessage.error(e.message)
    router.push('/servers')
    return
  }
  load()
})

onBeforeUnmount(() => {
  window.removeEventListener('dragover', preventWindowFileDrop)
  window.removeEventListener('drop', preventWindowFileDrop)
})
</script>

<template>
  <div class="files-page">
    <div class="files-toolbar pr-card">
      <el-button :icon="Back" link @click="router.push('/servers')">返回</el-button>
      <div class="files-title">
        <span class="name">{{ server?.name }}</span>
        <el-tag v-if="server" :type="server.env === 'prod' ? 'danger' : 'info'" size="small">
          {{ server.env === 'prod' ? '生产' : server.env === 'test' ? '测试' : '开发' }}
        </el-tag>
        <el-button v-if="server" link type="primary" @click="router.push(`/servers/${id}/terminal`)">打开终端</el-button>
      </div>

      <el-breadcrumb separator="/" class="crumbs">
        <el-breadcrumb-item v-for="crumb in crumbs" :key="crumb.path">
          <a class="crumb-link" @click.prevent="crumbClick(crumb)">{{ crumb.name }}</a>
        </el-breadcrumb-item>
      </el-breadcrumb>

      <div class="files-actions">
        <el-button :icon="Refresh" circle title="刷新" @click="refresh" />
        <el-button :icon="FolderAdd" circle title="新建文件夹" @click="mkdir" />
        <el-upload
          ref="uploadRef"
          :show-file-list="false"
          :auto-upload="false"
          :on-change="onUploadChange"
        >
          <el-button type="primary" :icon="UploadIcon" :loading="uploading">
            {{ uploading ? (uploadTotal > 1 ? `上传中 ${uploadDone}/${uploadTotal}` : `上传 ${uploadPct}%`) : '上传' }}
          </el-button>
        </el-upload>
      </div>
    </div>

    <el-progress
      v-if="uploading"
      :percentage="uploadPct"
      :stroke-width="6"
      class="upload-bar"
      :format="() => uploadLabel"
    />

    <div
      class="files-body"
      :class="{ 'drag-active': dragActive }"
      @dragenter="onDragEnter"
      @dragover="onDragOver"
      @dragleave="onDragLeave"
      @drop="onDrop"
    >
      <div v-if="dragActive" class="drop-overlay">
        <el-icon class="drop-icon"><UploadFilled /></el-icon>
        <div class="drop-title">释放鼠标，上传到 {{ path }}</div>
        <div class="drop-hint">支持同时拖入多个文件{{ uploading ? '，自动排队上传' : '' }}</div>
      </div>

      <aside class="files-tree pr-card">
        <div class="tree-head">
          <span class="tree-title">目录</span>
          <span class="tree-path-text" :title="path">{{ path }}</span>
        </div>
        <div ref="treeBoxRef" class="tree-body">
          <div
            v-for="row in treeRows"
            :key="row.path"
            class="tree-row"
            :class="{ active: row.path === path }"
            :style="{ paddingLeft: `${8 + row.depth * 14}px` }"
            :title="row.path"
            @click="selectTreeDir(row)"
          >
            <span
              class="tree-toggle"
              :class="{ leaf: !row.hasChildren, expanded: row.expanded && row.hasChildren }"
              @click.stop="toggleTreeDir(row)"
            >
              <el-icon v-if="row.loading" class="is-loading"><Loading /></el-icon>
              <el-icon v-else-if="row.hasChildren"><CaretRight /></el-icon>
            </span>
            <el-icon v-if="row.expanded" class="tree-folder" color="#e6a23c"><FolderOpened /></el-icon>
            <el-icon v-else class="tree-folder" color="#e6a23c"><Folder /></el-icon>
            <span class="tree-name">{{ row.name }}</span>
          </div>
        </div>
      </aside>

      <div class="files-table pr-card">
        <el-table v-loading="loading" :data="entries" size="default" empty-text="目录为空">
          <el-table-column label="名称" min-width="220">
            <template #default="{ row }">
              <span class="file-name" :class="{ dir: row.isDir }" @click="enter(row)">
                <el-icon v-if="row.isDir" color="#e6a23c"><Folder /></el-icon>
                <span>{{ row.name }}</span>
              </span>
            </template>
          </el-table-column>
          <el-table-column label="大小" width="110">
            <template #default="{ row }">{{ fmtSize(row) }}</template>
          </el-table-column>
          <el-table-column label="权限" width="150">
            <template #default="{ row }">
              <span class="pr-mono">{{ row.mode }}</span>
            </template>
          </el-table-column>
          <el-table-column label="修改时间" width="180">
            <template #default="{ row }">{{ fmtTime(row.modTime) }}</template>
          </el-table-column>
          <el-table-column label="操作" width="280" class-name="nowrap-col">
            <template #default="{ row }">
              <el-button v-if="isEditable(row)" link type="primary" :icon="EditPen" @click="openEdit(row)">编辑</el-button>
              <el-button v-if="!row.isDir" link type="primary" :icon="Download" @click="download(row)">下载</el-button>
              <el-button link type="primary" @click="rename(row)">重命名</el-button>
              <el-button link type="danger" :icon="Delete" @click="remove(row)">删除</el-button>
            </template>
          </el-table-column>
        </el-table>
      </div>
    </div>

    <el-dialog v-model="editVisible" :title="`编辑 ${editName}`" width="760px" top="6vh" :close-on-click-modal="false">
      <div v-loading="editLoading" class="edit-body">
        <el-input
          v-model="editContent"
          type="textarea"
          :autosize="{ minRows: 16, maxRows: 26 }"
          class="edit-area"
          placeholder="文件内容"
          spellcheck="false"
        />
      </div>
      <template #footer>
        <div class="edit-footer">
          <span class="edit-meta" :title="editPath">{{ editPath }} · {{ editSize }} 字节</span>
          <div>
            <el-button @click="editVisible = false">取消</el-button>
            <el-button type="primary" :loading="editSaving" :disabled="editLoading" @click="saveEdit">保存</el-button>
          </div>
        </div>
      </template>
    </el-dialog>

    <el-dialog v-model="otpVisible" title="生产环境二次认证" width="360" :close-on-click-modal="false" @close="cancelOTP">
      <el-alert
        type="warning"
        :closable="false"
        show-icon
        title="生产服务器的写操作需要动态口令"
        description="请输入认证器 App 中的 6 位动态口令后继续。"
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
        <el-button type="primary" @click="submitOTP">确认执行</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
.files-page {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.files-toolbar {
  display: flex;
  align-items: center;
  gap: 14px;
  padding: 10px 16px;
  flex-wrap: wrap;
}

.files-title {
  display: flex;
  align-items: center;
  gap: 8px;
}

.files-title .name {
  font-weight: 600;
  font-size: 15px;
}

.crumbs {
  flex: 1;
  min-width: 160px;
}

.crumb-link {
  cursor: pointer;
  color: #2f6bff;
}

.files-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}

.upload-bar {
  width: 100%;
}

.files-body {
  position: relative;
  display: grid;
  grid-template-columns: clamp(168px, 20vw, 256px) minmax(0, 1fr);
  gap: 12px;
  align-items: start;
}

.files-body.drag-active {
  min-height: 200px;
}

.drop-overlay {
  position: absolute;
  inset: 0;
  z-index: 10;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  padding: 20px;
  border: 2px dashed var(--pr-brand);
  border-radius: 12px;
  background: rgba(240, 245, 255, 0.94);
  color: var(--pr-brand);
  pointer-events: none;
  text-align: center;
}

.drop-icon {
  font-size: 34px;
}

.drop-title {
  font-size: 15px;
  font-weight: 600;
  word-break: break-all;
}

.drop-hint {
  font-size: 12px;
  color: #6b7280;
}

.files-tree {
  padding: 10px 8px 12px;
  position: sticky;
  top: 8px;
  max-height: calc(100vh - 80px);
  overflow: auto;
}

.tree-head {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 2px 8px 8px;
}

.tree-title {
  flex: none;
  font-size: 13px;
  font-weight: 600;
  color: #4b5563;
}

.tree-path-text {
  min-width: 0;
  font-size: 11px;
  color: #9aa1ae;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.tree-body {
  min-height: 60px;
}

.tree-row {
  display: flex;
  align-items: center;
  gap: 4px;
  height: 32px;
  padding-right: 8px;
  border: 1px solid transparent;
  border-radius: 8px;
  cursor: pointer;
  font-size: 13px;
  color: var(--pr-text);
  user-select: none;
}

.tree-row:hover {
  background: #f4f6fb;
}

.tree-row.active {
  background: var(--pr-brand-soft);
  border-color: #c9d9ff;
  color: var(--pr-brand);
  font-weight: 600;
}

.tree-toggle {
  flex: none;
  width: 16px;
  height: 16px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: #9aa1ae;
  cursor: pointer;
}

.tree-toggle.leaf {
  cursor: default;
}

.tree-toggle .el-icon {
  font-size: 12px;
  transition: transform 0.15s ease;
}

.tree-toggle.expanded .el-icon:not(.is-loading) {
  transform: rotate(90deg);
}

.tree-folder {
  flex: none;
  font-size: 15px;
}

.tree-name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.files-table {
  padding: 6px 8px;
  min-width: 0;
}

.files-table :deep(.nowrap-col .cell) {
  white-space: nowrap;
}

.file-name {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  cursor: default;
}

.file-name.dir {
  cursor: pointer;
  color: #2f6bff;
  font-weight: 500;
}

.file-name.dir:hover {
  text-decoration: underline;
}

.otp-alert {
  margin-bottom: 14px;
}

.edit-body {
  min-height: 200px;
}

.edit-area :deep(.el-textarea__inner) {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 13px;
  line-height: 1.55;
  white-space: pre;
  overflow-x: auto;
}

.edit-footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}

.edit-meta {
  color: #8a919f;
  font-size: 12px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
</style>
