<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { CaretBottom, CaretRight, Check, Close, Delete, EditPen, Folder, Loading, Plus, Setting, UploadFilled } from '@element-plus/icons-vue'
import { useAuthStore } from '@/stores/auth'
import { useWorkbenchStore, type UploadTaskState } from '@/stores/workbench'
import {
  directoryApi,
  MAX_PACKAGE_BYTES,
  packageApi,
  projectApi,
  scriptApi,
  serverApi,
  userApi,
  type Directory,
  type Package,
  type Project,
  type ProjectHistoryItem,
  type ProjectTaskBrief,
  type Script,
  type Server,
  type User,
} from '@/api'
import { envMeta, formatDateTime, formatSize } from '@/utils/status'

const auth = useAuthStore()
const workbench = useWorkbenchStore()
const isAdmin = computed(() => auth.user?.role === 'admin')

const EMPTY_UPLOAD: UploadTaskState = { active: false, phase: '', pct: 0, retry: 0, error: '', package: null }

// ---------- 数据 ----------
const projects = ref<Project[]>([])
const current = ref<Project | null>(null)

// 上传/发布会话按项目存放在 workbench store 中，组件因路由切换卸载后状态仍保留：
// 返回工作台时沿用上次选中的项目，并实时恢复上传进度、错误与发布结果。
const currentState = computed(() => (current.value ? workbench.stateOf(current.value.id) : null))
const staged = computed(() => currentState.value?.staged ?? null)
const uploadState = computed<UploadTaskState>(() => currentState.value?.upload ?? EMPTY_UPLOAD)
const publishing = computed(() => currentState.value?.publishing ?? false)
const publishResult = computed(() => currentState.value?.publishResult ?? null)
const publishError = computed(() => currentState.value?.publishError ?? '')

// 顶层项目（没有上级）只作分组用途：不展示「项目设置」与上传/发布入口。
// 层级判断与树形归属一致，以 parentId 为准（服务端同样只认 parentId；编辑弹窗里「不选上级」即顶层）。
const isTopLevel = computed(() => !!current.value && !current.value.parentId)

// 工作项目树：父项目本身也是可发布项目，子项目仅作归属分组展示。
// 列表按扁平展示（不缩进），isChild 只用于在名称前加「子」标签，因此以实际挂载结果为准，
// 而不是 parentId —— 父项目不可见时会被提升为根，此时不应打子项目标签。
type ProjectTreeNode = Project & { children: ProjectTreeNode[]; isChild: boolean; isGroupStart: boolean }
const projectTree = computed<ProjectTreeNode[]>(() => {
  const nodes = new Map<number, ProjectTreeNode>()
  for (const p of projects.value) nodes.set(p.id, { ...p, children: [], isChild: false, isGroupStart: false })
  const roots: ProjectTreeNode[] = []
  for (const p of projects.value) {
    const node = nodes.get(p.id)
    if (!node) continue
    const parent = p.parentId ? nodes.get(p.parentId) : undefined
    // 父项目不可见（非管理员只返回被授权项目）时提升为根，避免节点凭空消失。
    if (parent && parent.id !== node.id) {
      node.isChild = true
      parent.children.push(node)
    } else roots.push(node)
  }
  // 每组（上级项目 + 其子项目）之间留一条浅灰分隔线，除首组外都算分组起点。
  roots.forEach((node, i) => {
    node.isGroupStart = i > 0
  })
  return roots
})
const treeRef = ref<any>(null)
// 用户手动收起的分组（按项目 id 记录）：列表刷新会重建树节点并默认展开，这里用于恢复收起状态。
const collapsedIds = new Set<number>()
const history = ref<ProjectHistoryItem[]>([])
const packages = ref<Package[]>([])
const servers = ref<Server[]>([])
const allDirs = ref<Directory[]>([])
const users = ref<User[]>([])
const scripts = ref<Script[]>([])

const loading = ref(false)
const selectedBatch = ref('')
let watchedBatch = ''

const uploadLabel = computed(() => {
  if (uploadState.value.phase === 'publish') return '校验通过，正在提交发布任务…'
  if (uploadState.value.retry > 0) return `网络中断，正在第 ${uploadState.value.retry} 次自动重试…`
  if (uploadState.value.pct >= 100) return '上传完成，正在校验文件格式并登记 SHA256…'
  return `上传中 ${uploadState.value.pct}%`
})

const dialog = reactive({
  createVisible: false,
  editVisible: false,
  settingsVisible: false,
  rollbackVisible: false,
  publishVisible: false,
  saving: false,
  editing: false,
  rollbacking: false,
  createForm: { name: '', description: '', scriptId: undefined as number | undefined, parentId: undefined as number | undefined },
  editForm: { id: 0, name: '', description: '', parentId: undefined as number | undefined },
  settingsForm: {
    directoryIds: [] as number[],
    memberIds: [] as number[],
    scriptId: undefined as number | undefined,
    policy: { backupBeforeDeploy: true, allowOverwrite: true, keepReleases: 5 },
  },
  otp: '',
})

let pollTimer: number | null = null

const hasProd = computed(() => !!current.value?.dirs.some((d) => d.serverEnv === 'prod'))
const preScripts = computed(() => scripts.value.filter((s) => s.phase === 'precheck'))
const postScripts = computed(() => scripts.value.filter((s) => s.phase === 'postdeploy'))

// 本次发布使用的脚本：默认取项目设置，可在发布前覆盖或清空。
const publishPreScriptId = ref<number | undefined>(undefined)
const publishScriptId = ref<number | undefined>(undefined)
const publishPreScriptName = computed(() => scripts.value.find((s) => s.id === publishPreScriptId.value)?.name || '')
const publishScriptName = computed(() => scripts.value.find((s) => s.id === publishScriptId.value)?.name || '')

watch(
  () => current.value?.id,
  () => {
    publishScriptId.value = current.value?.scriptId || undefined
    publishPreScriptId.value = undefined
  },
)

// ---------- 执行步骤 ----------
// 节点状态统一枚举：pending 等待 / running 进行中 / success 完成 / failed 失败 / canceled 取消 / skipped 跳过
type FlowState = 'pending' | 'running' | 'success' | 'failed' | 'canceled' | 'skipped'

interface FlowNode {
  key: string
  label: string
  detail: string
  state: FlowState
}

interface TaskFlowNode {
  key: string
  label: string
  title: string
  state: FlowState
}

// 与后端任务 stage 一一对应，顺序即执行顺序（queued 表示尚未开始，done 表示全部收尾）
const STAGE_SEQ = ['queued', 'prepare', 'precheck', 'backup', 'upload', 'verify', 'unpack', 'script', 'done']
const STAGE_LABEL: Record<string, string> = {
  queued: '排队中',
  prepare: '准备部署目录',
  precheck: '执行前置校验',
  backup: '备份现有版本',
  upload: '上传安装包',
  verify: '校验安装包',
  unpack: '解包与替换',
  script: '执行部署脚本',
  done: '收尾完成',
}

function stageIdx(stage: string) {
  const i = STAGE_SEQ.indexOf(stage)
  return i < 0 ? 0 : i
}

const runningBatch = computed(() => history.value.find((h) => h.status === 'running') || null)

// 当前流程关联的批次：发布刚受理时按 batchNo 精确关联；未选新包时回放进行中批次。
// 新选文件待上传时不沿用历史批次，避免老批次的完成态污染当前上传节点。
const flowBatch = computed(() => {
  const batchNo = publishResult.value?.batchNo
  if (batchNo) return history.value.find((h) => h.batchNo === batchNo) || null
  if (!staged.value && !publishing.value) return runningBatch.value
  return null
})

const flowVisible = computed(
  () => !!staged.value || publishing.value || uploadState.value.active || !!publishResult.value || !!runningBatch.value,
)

// 批次内多目录并行时：任一任务失败即按失败展示；运行中取进度最低的未完成任务代表整体阶段
const flowBatchProgress = computed(() => {
  const b = flowBatch.value
  if (!b) return { status: '', stage: '' }
  const failed = b.tasks.find((t) => t.status === 'failed')
  if (failed) return { status: 'failed', stage: failed.stage }
  if (b.status === 'success') return { status: 'success', stage: 'done' }
  const unfinished = b.tasks.filter((t) => !['success', 'failed', 'canceled'].includes(t.status))
  if (!unfinished.length) return { status: 'canceled', stage: b.tasks[0]?.stage || 'queued' }
  const current = [...unfinished].sort((a, x) => a.progress - x.progress)[0]
  return { status: 'running', stage: current.stage || 'queued' }
})

// 脚本节点以批次任务固化快照为准（避免发布后改选脚本导致节点失真）；尚未受理时取当前下拉选择
const flowScripts = computed(() => {
  const task = flowBatch.value?.tasks[0]
  if (task && (task.preScriptName !== undefined || task.scriptName !== undefined)) {
    return {
      hasPre: !!task.preScriptName,
      hasPost: !!task.scriptName,
      preName: task.preScriptName || '',
      postName: task.scriptName || '',
    }
  }
  return {
    hasPre: !!publishPreScriptId.value,
    hasPost: !!publishScriptId.value,
    preName: publishPreScriptName.value,
    postName: publishScriptName.value,
  }
})

// 根据批次当前 stage 推导阶段节点状态
function stageFlowNode(
  key: string,
  label: string,
  stages: string[],
  text: { running: (stage: string) => string; success: string; pending: string },
): FlowNode {
  const bp = flowBatchProgress.value
  if (!bp.stage) return { key, label, detail: text.pending, state: 'pending' }
  if (bp.status === 'success') return { key, label, detail: text.success, state: 'success' }
  const cur = stageIdx(bp.stage)
  const max = Math.max(...stages.map(stageIdx))
  if (bp.status === 'failed' || bp.status === 'canceled') {
    if (stages.includes(bp.stage)) {
      return {
        key,
        label,
        state: bp.status === 'failed' ? 'failed' : 'canceled',
        detail: bp.status === 'failed' ? `失败于「${STAGE_LABEL[bp.stage] || bp.stage}」` : '任务已取消',
      }
    }
    return max < cur
      ? { key, label, detail: text.success, state: 'success' }
      : { key, label, detail: '未执行', state: 'pending' }
  }
  if (stages.includes(bp.stage)) return { key, label, detail: text.running(bp.stage), state: 'running' }
  if (max < cur) return { key, label, detail: text.success, state: 'success' }
  return { key, label, detail: bp.stage === 'queued' ? '等待任务开始' : text.pending, state: 'pending' }
}

const flowNodes = computed<FlowNode[]>(() => {
  const u = uploadState.value
  const st = staged.value
  // 已受理批次（含刷新页面后恢复的进行中批次）意味着上传与发布节点均已完成
  const acceptedBatchNo = flowBatch.value?.batchNo || publishResult.value?.batchNo || ''
  const uploadDone = !!acceptedBatchNo || st?.mode === 'pkg' || !!u.package
  const { hasPre, hasPost, preName, postName } = flowScripts.value

  // 1. 上传安装包
  let uploadNode: FlowNode
  if (st?.mode === 'pkg') {
    uploadNode = { key: 'upload', label: '上传安装包', detail: '使用历史安装包', state: 'success' }
  } else if (u.active && u.phase === 'upload') {
    uploadNode = {
      key: 'upload',
      label: '上传安装包',
      detail: u.retry > 0 ? `网络中断，第 ${u.retry} 次重试…` : `上传中 ${u.pct}%`,
      state: 'running',
    }
  } else if (uploadDone) {
    uploadNode = { key: 'upload', label: '上传安装包', detail: '已校验并登记 SHA256', state: 'success' }
  } else if (u.error && !u.active) {
    uploadNode = { key: 'upload', label: '上传安装包', detail: '上传失败，可重试', state: 'failed' }
  } else {
    uploadNode = { key: 'upload', label: '上传安装包', detail: '等待上传', state: 'pending' }
  }

  // 2. 提交发布
  let publishNode: FlowNode
  if (acceptedBatchNo) {
    publishNode = {
      key: 'publish',
      label: '提交发布',
      detail: `已受理 · ${acceptedBatchNo}`,
      state: 'success',
    }
  } else if (u.active && u.phase === 'publish') {
    publishNode = { key: 'publish', label: '提交发布', detail: '正在受理发布任务…', state: 'running' }
  } else if (publishError.value && uploadDone && !publishing.value) {
    publishNode = { key: 'publish', label: '提交发布', detail: '发布请求失败', state: 'failed' }
  } else {
    publishNode = {
      key: 'publish',
      label: '提交发布',
      detail: uploadDone ? '等待提交' : '上传完成后提交',
      state: 'pending',
    }
  }

  const prepareNode = stageFlowNode('prepare', '准备部署', ['prepare'], {
    running: () => '准备部署目录',
    success: '目录已就绪',
    pending: '等待任务开始',
  })

  const precheckNode: FlowNode = hasPre
    ? stageFlowNode('precheck', '前置校验', ['precheck'], {
        running: () => `执行中${preName ? ` · ${preName}` : ''}`,
        success: preName ? `已通过 · ${preName}` : '已通过',
        pending: preName || '等待执行',
      })
    : { key: 'precheck', label: '前置校验', detail: '未选择，跳过', state: 'skipped' }

  const deployNode = stageFlowNode('deploy', '更新目录', ['backup', 'upload', 'verify', 'unpack'], {
    running: (stage) => STAGE_LABEL[stage] || stage,
    success: `${flowBatch.value?.tasks.length || current.value?.dirs.length || 0} 个目录已更新`,
    pending: '等待执行',
  })

  const scriptNode: FlowNode = hasPost
    ? stageFlowNode('script', '执行脚本', ['script'], {
        running: () => `执行中${postName ? ` · ${postName}` : ''}`,
        success: postName ? `已完成 · ${postName}` : '已完成',
        pending: postName || '等待执行',
      })
    : { key: 'script', label: '执行脚本', detail: '未选择，跳过', state: 'skipped' }

  return [uploadNode, publishNode, prepareNode, precheckNode, deployNode, scriptNode]
})
const canManage = computed(() => {
  const p = current.value
  if (!p || !auth.user) return false
  return isAdmin.value || p.ownerId === auth.user.id
})

// 树节点操作权限与项目设置一致：管理员或项目创建者可改名/删除；新建子项目不做限制（后端校验）。
function canManageNode(p: Project) {
  return isAdmin.value || p.ownerId === auth.user?.id
}

// 编辑弹窗的上级项目候选：排除自己（子孙由后端防环校验兜底）。
const editParentOptions = computed(() => projects.value.filter((p) => p.id !== dialog.editForm.id))

// 选中项变化或项目列表刷新后同步高亮，保证树里始终能定位当前项目；
// 列表刷新会重建树节点（默认展开），这里把用户已收起的节点按 id 重新收起，避免状态被刷新重置。
watch(
  [projectTree, () => current.value?.id],
  async () => {
    await nextTick()
    if (current.value) treeRef.value?.setCurrentKey(current.value.id)
    collapsedIds.forEach((id) => treeRef.value?.getNode?.(id)?.collapse())
  },
  { immediate: true },
)

const selectedHistory = computed(() => history.value.find((h) => h.batchNo === selectedBatch.value) || null)
const activeBatch = computed(() => history.value.find((h) => h.status === 'running') || history.value[0] || null)

// 批次卡片内每个目录任务的阶段节点：与后端 task_steps 阶段一一对应，随 1.5s 轮询推进
function buildTaskFlow(t: ProjectTaskBrief): TaskFlowNode[] {
  const hasPre = !!t.preScriptName
  const hasPost = !!t.scriptName
  const defs: { key: string; label: string; stages: string[]; skipped?: boolean; title?: string }[] = [
    { key: 'prepare', label: '准备', stages: ['prepare'] },
    { key: 'precheck', label: '前置校验', stages: ['precheck'], skipped: !hasPre, title: t.preScriptName },
    { key: 'backup', label: '备份', stages: ['backup'] },
    { key: 'upload', label: '上传包', stages: ['upload'] },
    { key: 'verify', label: '校验', stages: ['verify'] },
    { key: 'unpack', label: '解包', stages: ['unpack'] },
    { key: 'script', label: '执行脚本', stages: ['script'], skipped: !hasPost, title: t.scriptName },
  ]
  const cur = stageIdx(t.stage)
  return defs.map((d) => {
    const title = d.title || d.label
    if (d.skipped) return { key: d.key, label: d.label, title, state: 'skipped' as FlowState }
    if (t.status === 'success') return { key: d.key, label: d.label, title, state: 'success' as FlowState }
    const max = Math.max(...d.stages.map(stageIdx))
    if (t.status === 'failed' || t.status === 'canceled' || t.status === 'interrupted') {
      if (d.stages.includes(t.stage)) {
        return {
          key: d.key,
          label: d.label,
          title,
          state: (t.status === 'canceled' ? 'canceled' : 'failed') as FlowState,
        }
      }
      return { key: d.key, label: d.label, title, state: (max < cur ? 'success' : 'pending') as FlowState }
    }
    if (d.stages.includes(t.stage)) return { key: d.key, label: d.label, title, state: 'running' as FlowState }
    return { key: d.key, label: d.label, title, state: (max < cur ? 'success' : 'pending') as FlowState }
  })
}

const taskFlows = computed<Record<number, TaskFlowNode[]>>(() => {
  const map: Record<number, TaskFlowNode[]> = {}
  for (const t of activeBatch.value?.tasks || []) map[t.id] = buildTaskFlow(t)
  return map
})

// 选中批次即项目当前版本时（如仅有一条发布记录），回滚无意义，禁用按钮。
const selectedIsCurrent = computed(() =>
  !!selectedHistory.value && !!current.value && selectedHistory.value.projectVersion === current.value.version,
)
const rollbackDisabled = computed(() => {
  const h = selectedHistory.value
  if (!h) return true
  return h.status !== 'success' || selectedIsCurrent.value
})

const memberNames = computed(() => (current.value?.members || []).map((m) => m.displayName || m.username))

// 成员下拉选项：用户列表 + 当前项目成员兜底。
// 用户列表可能尚未加载（例如打开设置过早），或成员被角色过滤；
// 只依赖 users 会让 el-select 找不到匹配项，直接回显成 3、4、5 这样的原始 ID。
const memberOptions = computed(() => {
  const options = new Map<number, { id: number; label: string }>()
  for (const u of users.value) {
    if (u.role === 'admin') continue
    options.set(u.id, { id: u.id, label: `${u.displayName || u.username}（${u.username}）` })
  }
  for (const m of current.value?.members || []) {
    if (!options.has(m.id)) {
      options.set(m.id, { id: m.id, label: `${m.displayName || m.username}（${m.username}）` })
    }
  }
  return Array.from(options.values())
})

function fmtTime(iso: string) {
  if (!iso) return '—'
  return new Date(iso).toLocaleString('zh-CN', { hour12: false })
}

const statusMeta: Record<string, { label: string; type: 'success' | 'danger' | 'warning' | 'primary' | 'info' }> = {
  success: { label: '成功', type: 'success' },
  failed: { label: '失败', type: 'danger' },
  running: { label: '进行中', type: 'primary' },
  canceled: { label: '已取消', type: 'info' },
}

const envTag = (env: string) => envMeta(env) || { label: env, type: 'info' }

// ---------- 加载 ----------
// 已有数据时走静默刷新：不弹全屏 loading 遮罩，避免整块闪白与二次布局。
async function loadProjects(keepSelection = true) {
  const showMask = !projects.value.length
  if (showMask) loading.value = true
  try {
    const list = await projectApi.list()
    projects.value = list
    // 返回工作台时优先恢复 store 中记住的上次选中项目；项目已删除/无权限时回退到列表首项。
    const preferredId = keepSelection ? current.value?.id : workbench.selectedProjectId
    const preferred = preferredId ? list.find((p) => p.id === preferredId) : undefined
    current.value = preferred || list[0] || null
    if (current.value) {
      workbench.setSelectedProject(current.value.id)
      await refreshHistory()
      if (history.value.some((h) => h.status === 'running')) startPolling()
      else stopPolling()
    } else {
      workbench.setSelectedProject(null)
      history.value = []
    }
  } catch (e: any) {
    ElMessage.error(e.message)
  } finally {
    if (showMask) loading.value = false
  }
}

// 最近上传按当前项目拉取：切换项目时只看到该项目下自己上传的包。
async function loadPackages() {
  const projectID = current.value?.id
  if (!projectID) {
    packages.value = []
    return
  }
  try {
    const list = await packageApi.list(projectID)
    // 快速切换项目时丢弃过期响应，避免列表错位
    if (current.value?.id === projectID) packages.value = list
  } catch (e: any) {
    ElMessage.error(e.message)
  }
}

watch(() => current.value?.id, () => void loadPackages())

// 上传在后台完成（包括切换页面期间完成）后，若当前正停留在该项目则刷新最近上传列表。
watch(
  () => currentState.value?.upload.package?.id,
  (pkgId) => {
    if (pkgId) void loadPackages()
  },
)

// 发布请求在后台成功（包括切换页面期间成功）后刷新发布历史并恢复批次轮询。
watch(
  () => currentState.value?.publishResult?.batchNo,
  (batchNo, prev) => {
    if (!batchNo || batchNo === prev) return
    selectedBatch.value = ''
    void refreshHistory().then(() => {
      if (history.value.some((h) => h.status === 'running')) startPolling()
      else stopPolling()
    })
  },
)

async function refreshHistory() {
  if (!current.value) return
  try {
    history.value = await projectApi.history(current.value.id)
  } catch {
    /* 轮询失败静默，下轮重试 */
  }
}

function startPolling() {
  if (pollTimer !== null) return
  const running = history.value.find((h) => h.status === 'running')
  if (running) watchedBatch = running.batchNo
  pollTimer = window.setInterval(async () => {
    await refreshHistory()
    if (!history.value.some((h) => h.status === 'running')) {
      stopPolling()
      const finished = history.value.find((h) => h.batchNo === watchedBatch)
      if (finished) {
        if (finished.status === 'success') {
          ElMessage.success(`发布完成：${finished.projectVersion}（批次 ${finished.batchNo}）`)
        } else if (finished.status === 'failed') {
          ElMessage.error(`发布失败：${finished.projectVersion}（批次 ${finished.batchNo}），请查看批次内任务日志`)
        } else {
          ElMessage.info(`发布已取消：${finished.projectVersion}（批次 ${finished.batchNo}）`)
        }
      }
      watchedBatch = ''
      // 批次结算后同步项目版本号
      const list = await projectApi.list()
      projects.value = list
      current.value = list.find((p) => p.id === current.value?.id) || list[0] || null
    }
  }, 1500)
}

function stopPolling() {
  if (pollTimer !== null) {
    window.clearInterval(pollTimer)
    pollTimer = null
  }
}

function selectProject(p: Project) {
  if (p.id === current.value?.id) return
  stopPolling()
  watchedBatch = ''
  current.value = p
  workbench.setSelectedProject(p.id)
  selectedBatch.value = ''
  // 选中状态按项目保存在 store 中：切换项目不会丢弃另一项目的待发布文件或上传进度。
  refreshHistory().then(() => {
    if (history.value.some((h) => h.status === 'running')) startPolling()
  })
}

async function loadUsers() {
  if (!isAdmin.value) return
  try {
    users.value = await userApi.list()
  } catch {
    /* 非管理员拉取用户列表会 403；管理员偶发失败时保留已有列表 */
  }
}

onMounted(async () => {
  // 用户列表独立加载：包/服务器/脚本/目录任一失败都不应让成员下拉失去候选
  void loadUsers()
  await loadProjects(false)
  try {
    const [sv, sc] = await Promise.all([serverApi.list(), scriptApi.list()])
    servers.value = sv
    scripts.value = sc
    allDirs.value = await directoryApi.list()
  } catch {
    /* 各列表有独立的失败提示，这里不再级联吞掉其他请求 */
  }
})

onBeforeUnmount(stopPolling)

// ---------- 新建 / 编辑项目 ----------
function openCreate(parent?: Project) {
  dialog.createForm = { name: '', description: '', scriptId: undefined, parentId: parent?.id }
  dialog.createVisible = true
}

async function saveCreate() {
  if (!dialog.createForm.name.trim()) {
    ElMessage.warning('请填写项目名称')
    return
  }
  dialog.saving = true
  try {
    const p = await projectApi.create(dialog.createForm)
    dialog.createVisible = false
    // 服务端按 id 升序返回列表，新项目追加到末尾即可与后续刷新保持一致；
    // 这里只做增量插入，避免 loadProjects 全量重载引起树重建与遮罩闪烁。
    projects.value = [...projects.value, p]
    // 新项目必然没有发布记录与安装包：先清空再切换，避免短暂回显上一个项目的内容。
    history.value = []
    packages.value = []
    ElMessage.success(
      p.parentId
        ? `已创建子项目「${p.name}」，请在项目设置中绑定更新目录与成员`
        : `已创建顶层项目「${p.name}」，请在其子项目中配置目录并发布`,
    )
    // 只切一次选中态：历史、安装包各拉取一次，不再二次触发列表刷新。
    selectProject(p)
    await nextTick()
    // 新节点可能落在列表可视区之外：仅按需滚动到可见位置（block: nearest 不做多余滚动）。
    const row = treeRef.value?.$el?.querySelector?.(`[data-key="${p.id}"]`) as HTMLElement | null
    row?.scrollIntoView?.({ block: 'nearest' })
  } catch (e: any) {
    ElMessage.error(e.message)
  } finally {
    dialog.saving = false
  }
}

function openRename(p: Project) {
  dialog.editForm = { id: p.id, name: p.name, description: p.description || '', parentId: p.parentId || undefined }
  dialog.editVisible = true
}

async function saveRename() {
  const form = dialog.editForm
  if (!form.name.trim()) {
    ElMessage.warning('请填写项目名称')
    return
  }
  dialog.editing = true
  try {
    // parentId 传 0 表示移动到顶层
    const updated = await projectApi.update(form.id, {
      name: form.name.trim(),
      description: form.description.trim(),
      parentId: form.parentId ?? 0,
    })
    ElMessage.success('项目已保存')
    dialog.editVisible = false
    const idx = projects.value.findIndex((x) => x.id === updated.id)
    if (idx >= 0) projects.value[idx] = updated
    if (current.value?.id === updated.id) current.value = updated
  } catch (e: any) {
    ElMessage.error(e.message)
  } finally {
    dialog.editing = false
  }
}

function onNodeClick(data: ProjectTreeNode) {
  const p = projects.value.find((x) => x.id === data.id)
  if (p) selectProject(p)
}

// 行首箭头沿用 el-tree 自带的展开/收起：有子项目时切换状态并记住，叶子节点不响应。
function toggleNode(node: any) {
  if (!node?.childNodes?.length) return
  const id = node.data?.id
  if (node.expanded) {
    node.collapse()
    if (typeof id === 'number') collapsedIds.add(id)
  } else {
    node.expand()
    if (typeof id === 'number') collapsedIds.delete(id)
  }
}

// ---------- 项目设置 ----------
async function openSettings() {
  const p = current.value
  if (!p) return
  // 用户列表为空时等待补加载，避免成员下拉只剩已授权成员兜底或显示原始 ID。
  if (isAdmin.value && !users.value.length) await loadUsers()
  dialog.settingsForm = {
    directoryIds: p.dirs.map((d) => d.id),
    memberIds: p.members.map((m) => m.id),
    scriptId: p.scriptId || undefined,
    policy: {
      backupBeforeDeploy: p.dirs[0]?.backupBeforeDeploy ?? true,
      allowOverwrite: p.dirs[0]?.allowOverwrite ?? true,
      keepReleases: p.dirs[0]?.keepReleases ?? 5,
    },
  }
  dialog.settingsVisible = true
}

async function saveSettings() {
  const p = current.value
  if (!p) return
  dialog.saving = true
  try {
    const payload: Record<string, unknown> = {
      directoryIds: dialog.settingsForm.directoryIds,
      scriptId: dialog.settingsForm.scriptId ?? 0,
    }
    if (isAdmin.value) {
      payload.memberIds = dialog.settingsForm.memberIds
      payload.policy = dialog.settingsForm.policy
    }
    const updated = await projectApi.update(p.id, payload)
    ElMessage.success('项目设置已保存')
    dialog.settingsVisible = false
    const idx = projects.value.findIndex((x) => x.id === p.id)
    if (idx >= 0) {
      projects.value[idx] = updated
      current.value = updated
      publishScriptId.value = updated.scriptId || undefined
    }
  } catch (e: any) {
    ElMessage.error(e.message)
  } finally {
    dialog.saving = false
  }
}

async function removeProjectNode(p: Project) {
  try {
    await ElMessageBox.confirm(`确定删除项目「${p.name}」？绑定关系与成员授权将移除，历史任务保留。`, '删除项目', {
      type: 'warning',
      confirmButtonText: '删除',
      cancelButtonText: '取消',
      confirmButtonClass: 'el-button--danger',
    })
  } catch {
    return
  }
  try {
    await projectApi.remove(p.id)
    ElMessage.success('项目已删除')
    dialog.settingsVisible = false
    workbench.dropProject(p.id)
    if (current.value?.id === p.id) history.value = []
    await loadProjects(true)
  } catch (e: any) {
    // 有子项目时后端会拒绝删除并返回提示
    ElMessage.error(e.message)
  }
}

async function removeProject() {
  if (current.value) await removeProjectNode(current.value)
}

// ---------- 部署空间 ----------
function onFileChange(file: any) {
  const raw: File | undefined = file?.raw
  if (!raw || !current.value) return
  const name = raw.name.toLowerCase()
  if (!name.endsWith('.zip') && !name.endsWith('.jar')) {
    ElMessage.error('仅支持 .zip 与 .jar')
    return
  }
  if (raw.size > MAX_PACKAGE_BYTES) {
    ElMessage.error('单包不得超过 512MB')
    return
  }
  if (!workbench.stageFile(current.value.id, raw)) {
    ElMessage.warning('当前有上传/发布任务进行中，请稍候再选择文件')
  }
}

function pickRecent(pkg: Package) {
  if (!current.value) return
  if (!workbench.stagePackage(current.value.id, pkg)) return
}

async function clearStaged() {
  const p = current.value
  if (!p || !staged.value) return
  if (publishing.value) return
  // 本地上传前选中的文件仅需取消选择；已登记的历史包则连记录与仓库文件一起移除。
  if (staged.value.mode === 'pkg') {
    const pkg = staged.value.pkg
    try {
      await ElMessageBox.confirm(`将删除「${pkg.name}」及其仓库文件，且不可恢复。`, '移除安装包', {
        type: 'warning',
        confirmButtonText: '移除',
        cancelButtonText: '取消',
        confirmButtonClass: 'el-button--danger',
      })
    } catch {
      return
    }
    try {
      await packageApi.remove(pkg.id)
      packages.value = packages.value.filter((x) => x.id !== pkg.id)
      workbench.clearStaged(p.id)
      ElMessage.success('安装包已移除')
    } catch (e: any) {
      ElMessage.error(e.message)
    }
    return
  }
  workbench.clearStaged(p.id)
}

function dayKey(d: Date) {
  return `${d.getFullYear()}${String(d.getMonth() + 1).padStart(2, '0')}${String(d.getDate()).padStart(2, '0')}`
}

// 最近上传按 yyyyMMdd 分组：每个日期都是可折叠的分组标题。
// 默认当天展开、历史日期折叠，避免上传记录多时把部署空间撑得过长。
const collapsedDays = reactive<Record<string, boolean>>({})
const recentGroups = computed(() => {
  const groups = new Map<string, Package[]>()
  for (const p of packages.value) {
    const key = dayKey(new Date(p.createdAt))
    const items = groups.get(key)
    if (items) items.push(p)
    else groups.set(key, [p])
  }
  const today = dayKey(new Date())
  return [
    { key: today, isToday: true, items: groups.get(today) || [] },
    ...[...groups.entries()]
      .filter(([key]) => key !== today)
      .sort((a, b) => (a[0] < b[0] ? 1 : -1))
      .map(([key, items]) => ({ key, isToday: false, items })),
  ].filter((g) => g.items.length > 0)
})

function dayCollapsed(key: string, isToday: boolean) {
  // 显式记录折叠状态；未记录时当天默认展开、历史日期默认折叠
  return collapsedDays[key] ?? !isToday
}

function toggleDay(key: string, isToday: boolean) {
  collapsedDays[key] = !dayCollapsed(key, isToday)
}

const stagedText = computed(() => {
  if (!staged.value) return ''
  return staged.value.mode === 'file'
    ? `${staged.value.file.name}（${formatSize(staged.value.file.size)}）`
    : `${staged.value.pkg.name}（${formatSize(staged.value.pkg.size)}）`
})

const dirSummary = computed(() => {
  const dirs = current.value?.dirs || []
  if (!dirs.length) return '请先绑定更新目录'
  const envCount: Record<string, number> = {}
  dirs.forEach((d) => (envCount[d.serverEnv] = (envCount[d.serverEnv] || 0) + 1))
  const text = Object.entries(envCount)
    .map(([env, n]) => `${envMeta(env)?.label || env} ${n}`)
    .join(' / ')
  return `将发布至 ${dirs.length} 个目录（${text}）`
})

// ---------- 发布 ----------
function clickPublish() {
  const p = current.value
  if (!p) return
  if (publishing.value) return
  workbench.clearFeedback(p.id)
  if (!staged.value) {
    const message = '请先拖入或点选发布包'
    workbench.setPublishError(p.id, message)
    ElMessage.warning(message)
    return
  }
  if (!p.dirs.length) {
    const message = '该项目尚未绑定更新目录'
    workbench.setPublishError(p.id, message)
    ElMessage.warning(message)
    return
  }
  if (history.value.some((h) => h.status === 'running')) {
    const message = '该项目仍有发布任务进行中，请等待完成或取消后再试'
    workbench.setPublishError(p.id, message)
    ElMessage.warning(message)
    return
  }
  dialog.otp = ''
  if (hasProd.value) dialog.publishVisible = true
  else void doPublish()
}

async function doPublish() {
  const p = current.value
  if (!p || !staged.value) return
  if (hasProd.value && dialog.otp.length !== 6) {
    ElMessage.warning('生产环境需要输入 6 位动态口令')
    return
  }
  // 上传与发布流程完全托管在 store：页面卸载不会中断，已成功的上传记录可被重试复用。
  const outcome = await workbench.publishProject(p.id, {
    preScriptId: publishPreScriptId.value,
    scriptId: publishScriptId.value,
    otp: dialog.otp || undefined,
  })
  if (outcome.ok && dialog.publishVisible) dialog.publishVisible = false
}

// ---------- 历史与回滚 ----------
function selectBatch(h: ProjectHistoryItem) {
  selectedBatch.value = selectedBatch.value === h.batchNo ? '' : h.batchNo
}

function clickRollback() {
  const h = selectedHistory.value
  if (!h) return
  if (h.status !== 'success') {
    ElMessage.warning('仅发布成功的记录可以回滚')
    return
  }
  if (current.value && h.projectVersion === current.value.version) {
    ElMessage.warning('项目当前已处于该版本')
    return
  }
  dialog.otp = ''
  dialog.rollbackVisible = true
}

async function doRollback() {
  const p = current.value
  const h = selectedHistory.value
  if (!p || !h) return
  if (hasProd.value && dialog.otp.length !== 6) {
    ElMessage.warning('生产环境需要输入 6 位动态口令')
    return
  }
  dialog.rollbacking = true
  try {
    await projectApi.rollback(p.id, { batchNo: h.batchNo, otp: dialog.otp || undefined })
    ElMessage.success(`回滚任务已受理，正在回退至 ${h.projectVersion}`)
    dialog.rollbackVisible = false
    selectedBatch.value = ''
    await refreshHistory()
    startPolling()
  } catch (e: any) {
    ElMessage.error(e.message)
  } finally {
    dialog.rollbacking = false
  }
}

const dirLabel = (d: Directory) => {
  const s = servers.value.find((x) => x.id === d.serverId)
  return s ? `${s.name} · ${s.env} · ${d.path}` : d.path
}

function closePublishResult() {
  if (current.value) workbench.clearPublishResult(current.value.id)
}
</script>

<template>
  <div class="pr-page ws-page">
    <div class="pr-page-head">
      <div>
        <h2 class="pr-title">项目工作台</h2>
        <p class="pr-subtitle">选中项目 → 拖入发布包 → 一键发布；发布历史支持回滚到之前上传的压缩包。</p>
      </div>
      <el-button type="primary" :icon="Plus" @click="openCreate()">新建项目</el-button>
    </div>

    <div v-loading="loading" class="ws-grid">
      <!-- 项目列表 -->
      <aside class="col-list">
        <div class="pr-card list-card">
          <div class="list-head">
            <h3 class="card-title"><el-icon><Folder /></el-icon>工作项目</h3>
            <!-- 行内空间窄，三个操作统一放在标题栏，作用于当前选中项目 -->
            <div class="list-ops">
              <button
                type="button"
                class="ops-btn"
                :disabled="!current"
                title="在选中项目下新建子项目"
                @click="openCreate(current ?? undefined)"
              >
                <el-icon><Plus /></el-icon>
              </button>
              <button
                type="button"
                class="ops-btn"
                :disabled="!current || !canManageNode(current)"
                title="编辑选中项目"
                @click="current && openRename(current)"
              >
                <el-icon><EditPen /></el-icon>
              </button>
              <button
                type="button"
                class="ops-btn danger"
                :disabled="!current || !canManageNode(current)"
                title="删除选中项目"
                @click="current && removeProjectNode(current)"
              >
                <el-icon><Delete /></el-icon>
              </button>
            </div>
          </div>
          <div class="proj-items">
            <el-tree
              v-if="projectTree.length"
              ref="treeRef"
              class="proj-tree"
              :data="projectTree"
              node-key="id"
              :props="{ label: 'name', children: 'children' }"
              :expand-on-click-node="false"
              :indent="0"
              highlight-current
              :current-node-key="current?.id"
              default-expand-all
              @node-click="onNodeClick"
            >
              <template #default="{ node, data }">
                <div class="proj-node" :class="{ 'group-start': data.isGroupStart }">
                  <!-- 原圆点位置换成折叠箭头：有子项目时可点开/收起（沿用 el-tree 展开状态），叶子行留同尺寸空位保证名称对齐 -->
                  <span
                    class="proj-toggle"
                    :class="{ expanded: node.expanded, 'is-leaf': !node.childNodes.length }"
                    :title="!node.childNodes.length ? undefined : node.expanded ? '收起子项目' : '展开子项目'"
                    @click.stop="toggleNode(node)"
                  >
                    <el-icon v-if="node.childNodes.length"><CaretRight /></el-icon>
                  </span>
                  <!-- 扁平列表不缩进，用「子」标签表达归属：紧跟在上级项目行之后 -->
                  <span v-if="data.isChild" class="proj-child-tag" title="子项目">子</span>
                  <!-- 行内只放名称，版本号不在此展示（选中后可在右侧信息卡查看） -->
                  <span class="proj-name" :title="data.name">{{ data.name }}</span>
                </div>
              </template>
            </el-tree>
            <el-empty v-if="!projects.length" description="还没有工作项目" :image-size="70" />
          </div>
          <div class="list-foot">
            <span>共 {{ projects.length }} 个项目</span>
            <span>{{ isAdmin ? '全部项目可见' : '仅显示被授权项目' }}</span>
          </div>
        </div>
      </aside>

      <!-- 工作台 -->
      <section class="col-main" v-if="current">
        <div class="pr-card head-card">
          <div class="head-row">
            <span class="proj-title">{{ current.name }}</span>
            <el-tag effect="plain" class="code-tag">{{ current.code }}</el-tag>
            <el-tag type="primary" effect="plain" class="ver-tag pr-mono">{{ current.version }}</el-tag>
            <span class="head-right">
              <el-tag v-for="m in current.members" :key="m.id" effect="light" type="info" class="member-tag">
                {{ m.displayName || m.username }}
              </el-tag>
              <el-button v-if="!isTopLevel" :icon="Setting" @click="openSettings" :disabled="!canManage">项目设置</el-button>
            </span>
          </div>
          <div class="proj-desc" v-if="current.description">{{ current.description }}</div>
          <div class="proj-tip" v-if="isTopLevel">顶层项目用于分组：更新目录、上传与发布请在其子项目中操作。</div>
        </div>

        <div class="pr-card" v-if="!isTopLevel || current.dirs.length">
          <h3 class="card-title">更新目录</h3>
          <div class="card-sub">项目绑定的部署目标，发布时同包更新全部目录</div>
          <div class="dir-row" v-for="d in current.dirs" :key="d.id">
            <el-tag :type="envTag(d.serverEnv).type" size="small" effect="light">{{ envTag(d.serverEnv).label }}</el-tag>
            <div class="dir-main">
              <div class="dir-path pr-mono">{{ d.path }}</div>
              <div class="dir-meta">{{ d.serverName }} · {{ d.backupBeforeDeploy ? `发布前备份，保留 ${d.keepReleases} 版` : '不备份' }} · {{ d.allowOverwrite ? '允许覆盖' : '仅新增' }} · {{ d.packageMode === 'upload' ? '仅上传压缩包' : '自动解压' }}</div>
            </div>
          </div>
          <el-alert
            v-if="!current.dirs.length"
            type="info"
            :closable="false"
            title="尚未绑定更新目录"
            description="点击右上角「项目设置」，从已纳管服务器的目录中选择绑定。"
          />
        </div>

        <div class="pr-card deploy-card" v-if="!isTopLevel">
          <h3 class="card-title">部署空间</h3>
          <div class="card-sub">把发布包拖入下方区域，或从最近上传中选择</div>

          <el-upload drag :auto-upload="false" :show-file-list="false" :on-change="onFileChange" accept=".zip,.jar" class="uploader" :disabled="!current.dirs.length || publishing">
            <el-icon class="upload-icon"><UploadFilled /></el-icon>
            <div class="upload-text">拖拽 zip / jar 到此处，或点击选择文件</div>
            <div class="upload-hint">单包上限 512MB；支持断点续传与相同文件秒传</div>
          </el-upload>

          <div class="pkg-list" v-if="packages.length">
            <div class="pkg-head">最近上传<span style="font-weight: 400; font-size: 11px; opacity: 0.65">（仅显示本项目上传）</span></div>
            <template v-for="g in recentGroups" :key="g.key">
              <div class="pkg-day pkg-day-head" @click="toggleDay(g.key, g.isToday)">
                <el-icon class="pkg-caret" :class="{ folded: dayCollapsed(g.key, g.isToday) }"><CaretBottom /></el-icon>
                <span>{{ g.isToday ? `今天（${g.key}）` : g.key }}</span>
                <span class="pkg-day-count">{{ g.items.length }} 个</span>
              </div>
              <template v-if="!dayCollapsed(g.key, g.isToday)">
                <div
                  v-for="p in g.items"
                  :key="p.id"
                  class="pkg-item"
                  :class="{ active: staged?.mode === 'pkg' && staged.pkg.id === p.id, disabled: publishing }"
                  @click="pickRecent(p)"
                >
                  <el-tag size="small" effect="plain">{{ p.kind.toUpperCase() }}</el-tag>
                  <span class="pkg-name">{{ p.name }}</span>
                  <span class="pkg-time">{{ formatDateTime(p.createdAt) }}</span>
                  <span class="pkg-size">{{ formatSize(p.size) }}</span>
                  <span class="pkg-hash pr-mono">{{ p.sha256.slice(0, 12) }}…</span>
                </div>
              </template>
            </template>
          </div>

          <div class="staged" v-if="staged">
            <el-icon class="staged-icon"><UploadFilled /></el-icon>
            <div class="staged-main">
              <div class="staged-name">
                <span>{{ stagedText }}</span>
                <el-tag
                  v-if="!uploadState.active"
                  size="small"
                  :type="uploadState.error ? 'danger' : uploadState.package ? 'success' : 'info'"
                  effect="light"
                >
                  {{ uploadState.error ? '上传失败' : uploadState.package ? '已上传' : '待发布' }}
                </el-tag>
              </div>
              <div class="staged-progress" v-if="uploadState.active">
                <el-progress
                  :percentage="uploadState.pct"
                  :stroke-width="6"
                  :show-text="false"
                  :status="uploadState.phase === 'publish' ? 'success' : undefined"
                />
                <span class="staged-pct">{{ uploadLabel }}</span>
              </div>
              <div class="staged-meta" v-else>
                {{
                  staged.mode === 'pkg'
                    ? `已选择历史安装包 · SHA256 ${staged.pkg.sha256.slice(0, 24)}…，发布时目标机再次校验`
                    : uploadState.package
                      ? `上传已完成 · SHA256 ${uploadState.package.sha256.slice(0, 24)}…，重试发布时不会重复上传`
                      : uploadState.error
                        ? '上传失败 · 点击重试可复用已上传分片继续传输'
                        : '待上传 · 点击发布后校验文件格式并登记 SHA256'
                }}
              </div>
            </div>
            <el-button v-if="publishError && !uploadState.active" link type="primary" @click="clickPublish">重试</el-button>
            <el-button link type="danger" :disabled="publishing" @click="clearStaged">移除</el-button>
          </div>

          <div class="script-pick">
            <div class="sp-item">
              <span class="sp-label">前置校验</span>
              <el-select v-model="publishPreScriptId" clearable size="small" placeholder="不执行">
                <el-option v-for="s in preScripts" :key="s.id" :label="`${s.name}（${s.timeoutSec}s）`" :value="s.id" />
              </el-select>
            </div>
            <div class="sp-item">
              <span class="sp-label">部署后脚本</span>
              <el-select v-model="publishScriptId" clearable size="small" placeholder="不执行">
                <el-option v-for="s in postScripts" :key="s.id" :label="`${s.name}（${s.timeoutSec}s）`" :value="s.id" />
              </el-select>
            </div>
          </div>
          <div class="script-hint">默认沿用项目设置中的部署后脚本，可在本次发布前调整或清空。</div>

          <div class="pub-bar">
            <span class="pub-summary">{{ dirSummary }}</span>
            <el-button type="primary" :disabled="!staged || !current.dirs.length || publishing" :loading="publishing" @click="clickPublish">发布项目</el-button>
          </div>

          <!-- 执行步骤：上传 → 发布受理 → 目标机各阶段节点，随上传进度与批次轮询实时推进 -->
          <div class="flow-card" v-if="flowVisible">
            <div class="flow-head">
              <span class="flow-title">执行步骤</span>
              <span class="flow-sub">实时同步上传、发布与目标机脚本执行节点</span>
            </div>
            <div class="flow-nodes">
              <template v-for="(n, ni) in flowNodes" :key="n.key">
                <div class="flow-node" :class="n.state">
                  <span class="flow-dot">
                    <el-icon v-if="n.state === 'success'"><Check /></el-icon>
                    <el-icon v-else-if="n.state === 'failed' || n.state === 'canceled'"><Close /></el-icon>
                    <el-icon v-else-if="n.state === 'running'" class="flow-spin"><Loading /></el-icon>
                    <span v-else-if="n.state === 'skipped'">–</span>
                    <span v-else>{{ ni + 1 }}</span>
                  </span>
                  <div class="flow-text">
                    <div class="flow-label">{{ n.label }}</div>
                    <div class="flow-detail" :title="n.detail">{{ n.detail }}</div>
                  </div>
                </div>
                <span v-if="ni < flowNodes.length - 1" class="flow-link" :class="{ done: n.state === 'success' }" />
              </template>
            </div>
          </div>

          <el-alert
            v-if="publishError"
            type="error"
            :closable="false"
            show-icon
            class="publish-alert"
            :title="`${uploadState.error ? '上传失败' : '发布失败'}：${publishError}`"
          />

          <el-alert
            v-if="publishResult"
            type="success"
            :closable="true"
            show-icon
            class="publish-alert"
            @close="closePublishResult"
          >
            <template #title>发布任务已受理</template>
            <div class="publish-result-line">
              批次 <span class="pr-mono">{{ publishResult.batchNo }}</span> · 版本
              <span class="pr-mono">{{ publishResult.version }}</span> · 正在执行
            </div>
            <div class="publish-result-tip">进度见下方批次卡片或右侧「发布历史」，完成后会提示最终结果。</div>
          </el-alert>

          <!-- 批次执行进度 -->
          <div class="batch" v-if="activeBatch">
            <div class="batch-head">
              <span>{{ activeBatch.kind === 'rollback' ? '回滚任务' : '发布任务' }} {{ activeBatch.batchNo }} · {{ statusMeta[activeBatch.status]?.label || activeBatch.status }}</span>
              <span class="batch-ver pr-mono">{{ activeBatch.projectVersion }}</span>
            </div>
            <div class="batch-task" v-for="t in activeBatch.tasks" :key="t.id">
              <div class="bt-line">
                <el-tag :type="envTag(servers.find((s) => s.name === t.serverName)?.env || 'dev').type" size="small" effect="light">
                  {{ envTag(servers.find((s) => s.name === t.serverName)?.env || 'dev').label }}
                </el-tag>
                <span class="bt-path pr-mono">{{ t.targetPath }}</span>
                <el-tag size="small" :type="statusMeta[t.status]?.type || 'info'" effect="light">{{ statusMeta[t.status]?.label || t.status }}</el-tag>
                <span class="bt-pct">{{ t.progress }}%</span>
              </div>
              <div class="tf-row" v-if="taskFlows[t.id]">
                <template v-for="(n, ni) in taskFlows[t.id]" :key="n.key">
                  <div class="tf-node" :class="n.state" :title="n.title">
                    <span class="tf-dot">
                      <el-icon v-if="n.state === 'success'"><Check /></el-icon>
                      <el-icon v-else-if="n.state === 'failed' || n.state === 'canceled'"><Close /></el-icon>
                      <el-icon v-else-if="n.state === 'running'" class="flow-spin"><Loading /></el-icon>
                      <span v-else-if="n.state === 'skipped'">–</span>
                    </span>
                    <span class="tf-label">{{ n.label }}</span>
                  </div>
                  <span v-if="ni < taskFlows[t.id].length - 1" class="tf-link" :class="{ done: n.state === 'success' }" />
                </template>
              </div>
              <el-progress :percentage="t.progress" :stroke-width="6" :show-text="false" />
              <div class="bt-msg" v-if="t.message && t.status !== 'success'">{{ t.message }}</div>
            </div>
          </div>
        </div>
      </section>

      <section class="col-main" v-else>
        <div class="pr-card"><el-empty description="选择或新建一个工作项目开始发布" /></div>
      </section>

      <!-- 发布历史 -->
      <aside class="col-hist">
        <div class="pr-card hist-card">
          <h3 class="card-title">发布历史</h3>
          <div class="card-sub" v-if="current">共 {{ history.length }} 次发布 · 点选记录可回滚</div>
          <div class="hist-hint">
            回滚 = 用该次上传的压缩包对项目全部目录重新发布，生成新任务并写入审计日志。
          </div>
          <div class="hist-rows">
            <div
              v-for="h in history"
              :key="h.batchNo"
              class="hist-row"
              :class="{ active: h.batchNo === selectedBatch }"
              @click="selectBatch(h)"
            >
              <div class="hist-line1">
                <span class="hist-ver pr-mono">{{ h.projectVersion }}</span>
                <el-tag v-if="h.kind === 'rollback'" size="small" type="primary" effect="light">回滚</el-tag>
                <el-tag size="small" :type="statusMeta[h.status]?.type || 'info'" effect="light">{{ statusMeta[h.status]?.label || h.status }}</el-tag>
                <span class="hist-time">{{ fmtTime(h.createdAt) }}</span>
              </div>
              <div class="hist-pkg pr-mono">{{ h.packageName }} · {{ formatSize(h.packageSize) }}</div>
              <div class="hist-meta">{{ h.operator }} · {{ h.tasks.length }} 个目录 · sha256 {{ h.sha256.slice(0, 10) }}…</div>
              <div class="hist-remark" v-if="h.remark">{{ h.remark }}</div>
            </div>
            <el-empty v-if="current && !history.length" description="暂无发布记录" :image-size="70" />
          </div>
          <div class="hist-foot" v-if="selectedHistory">
            <span>
              已选中 <b class="pr-mono">{{ selectedHistory.projectVersion }}</b> · {{ selectedHistory.packageName }}
              <template v-if="selectedHistory.status !== 'success'">（{{ statusMeta[selectedHistory.status]?.label }}）</template>
              <template v-else-if="selectedIsCurrent">（当前版本，无需回滚）</template>
            </span>
            <el-tooltip content="项目当前已处于该版本，回滚无意义" :disabled="!selectedIsCurrent" placement="top">
              <span>
                <el-button size="small" type="danger" plain :disabled="rollbackDisabled" @click="clickRollback">
                  回滚到此版本
                </el-button>
              </span>
            </el-tooltip>
          </div>
          <div class="hist-foot muted-foot" v-else>点选一条历史记录，可回滚到该次上传的压缩包</div>
        </div>
      </aside>
    </div>

    <!-- 新建项目 -->
    <el-dialog v-model="dialog.createVisible" :title="dialog.createForm.parentId ? '新建子项目' : '新建工作项目'" width="480px">
      <el-form label-width="92px">
        <el-form-item label="项目名称" required>
          <el-input v-model="dialog.createForm.name" placeholder="如：报表服务" />
        </el-form-item>
        <el-form-item label="描述">
          <el-input v-model="dialog.createForm.description" placeholder="一句话描述该项目" />
        </el-form-item>
        <el-form-item label="上级项目">
          <el-select v-model="dialog.createForm.parentId" clearable filterable placeholder="不选则创建为顶层项目" style="width: 100%">
            <el-option v-for="p in projects" :key="p.id" :label="p.name" :value="p.id" />
          </el-select>
          <div class="form-tip">子项目挂在所选项目下展示；顶层项目只作分组，不参与发布。</div>
        </el-form-item>
        <el-form-item label="部署后脚本" v-if="dialog.createForm.parentId">
          <el-select v-model="dialog.createForm.scriptId" clearable placeholder="不执行部署后脚本" style="width: 100%">
            <el-option v-for="s in postScripts" :key="s.id" :label="`${s.name}（${s.timeoutSec}s）`" :value="s.id" />
          </el-select>
          <div class="form-tip">发布时在全部目录更新完成后执行，之后可在项目设置中调整。</div>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="dialog.createVisible = false">取消</el-button>
        <el-button type="primary" :loading="dialog.saving" @click="saveCreate">创建项目</el-button>
      </template>
    </el-dialog>

    <!-- 编辑项目：改名、描述与归属调整 -->
    <el-dialog v-model="dialog.editVisible" title="编辑项目" width="480px">
      <el-form label-width="92px">
        <el-form-item label="项目名称" required>
          <el-input v-model="dialog.editForm.name" maxlength="64" placeholder="如：报表服务" @keyup.enter="saveRename" />
        </el-form-item>
        <el-form-item label="描述">
          <el-input v-model="dialog.editForm.description" maxlength="255" placeholder="一句话描述该项目" />
        </el-form-item>
        <el-form-item label="上级项目">
          <el-select v-model="dialog.editForm.parentId" clearable filterable placeholder="不选则移动为顶层项目" style="width: 100%">
            <el-option v-for="p in editParentOptions" :key="p.id" :label="p.name" :value="p.id" />
          </el-select>
          <div class="form-tip">调整归属只影响工作台展示层级，不影响发布配置与历史。</div>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="dialog.editVisible = false">取消</el-button>
        <el-button type="primary" :loading="dialog.editing" @click="saveRename">保存</el-button>
      </template>
    </el-dialog>

    <!-- 项目设置 -->
    <el-dialog v-model="dialog.settingsVisible" :title="`项目设置 · ${current?.name || ''}`" width="640px">
      <el-form label-width="110px">
        <el-form-item label="绑定更新目录">
          <el-select v-model="dialog.settingsForm.directoryIds" multiple filterable style="width: 100%" placeholder="选择已纳管服务器的部署目录">
            <el-option v-for="d in allDirs" :key="d.id" :label="dirLabel(d)" :value="d.id" />
          </el-select>
          <div class="form-tip">发布时同一个包会更新全部绑定目录。</div>
        </el-form-item>
        <el-form-item label="部署后脚本">
          <el-select v-model="dialog.settingsForm.scriptId" clearable placeholder="不执行部署后脚本" style="width: 100%">
            <el-option v-for="s in postScripts" :key="s.id" :label="`${s.name}（${s.timeoutSec}s）`" :value="s.id" />
          </el-select>
          <div class="form-tip">项目发布时统一执行该脚本；清空后发布只更新文件。</div>
        </el-form-item>
        <el-form-item label="项目成员" v-if="isAdmin">
          <el-select v-model="dialog.settingsForm.memberIds" multiple filterable style="width: 100%" placeholder="授权后成员可见并可操作本项目">
            <el-option v-if="!memberOptions.length" disabled value="__empty__" label="暂无可授权成员：请先在「用户与权限」创建子账号" />
            <el-option v-for="u in memberOptions" :key="u.id" :label="u.label" :value="u.id" />
          </el-select>
          <div class="form-tip">成员即子用户的可见范围：仅被授权的用户能在工作台看到该项目。</div>
        </el-form-item>
        <el-form-item label="发布策略" v-if="isAdmin && dialog.settingsForm.directoryIds.length">
          <div class="policy">
            <el-switch v-model="dialog.settingsForm.policy.backupBeforeDeploy" active-text="发布前备份" />
            <el-switch v-model="dialog.settingsForm.policy.allowOverwrite" active-text="允许覆盖" />
            <span class="policy-keep">保留 <el-input-number v-model="dialog.settingsForm.policy.keepReleases" :min="1" :max="20" size="small" /> 版</span>
          </div>
          <div class="form-tip">策略将同步写入全部绑定目录（目录策略为全局配置）。</div>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button v-if="canManage" type="danger" plain :icon="Delete" class="del-btn" @click="removeProject">删除项目</el-button>
        <el-button @click="dialog.settingsVisible = false">取消</el-button>
        <el-button type="primary" :loading="dialog.saving" @click="saveSettings">保存设置</el-button>
      </template>
    </el-dialog>

    <!-- 发布确认（含生产 OTP） -->
    <el-dialog v-model="dialog.publishVisible" title="确认发布" width="520px">
      <el-alert type="warning" :closable="false" show-icon title="本次发布包含生产环境目录" class="dlg-alert" />
      <el-alert v-if="publishError" type="error" :closable="false" show-icon :title="publishError" class="dlg-alert" />
      <div class="dlg-info">
        项目：<b>{{ current?.name }}</b> · {{ current?.dirs.length }} 个更新目录<br />
        发布包：<span class="pr-mono">{{ stagedText }}</span><br />
        执行脚本：前置 <b>{{ publishPreScriptName || '不执行' }}</b> · 后置 <b>{{ publishScriptName || '不执行' }}</b>
      </div>
      <div class="dlg-progress" v-if="uploadState.active">
        <el-progress :percentage="uploadState.pct" :stroke-width="8" :show-text="false" :status="uploadState.phase === 'publish' ? 'success' : undefined" />
        <span class="dlg-progress-text">{{ uploadLabel }}</span>
      </div>
      <el-input v-model="dialog.otp" maxlength="6" placeholder="6 位动态口令" class="otp-input" />
      <template #footer>
        <el-button @click="dialog.publishVisible = false">取消</el-button>
        <el-button type="primary" :loading="publishing" @click="doPublish">确认发布</el-button>
      </template>
    </el-dialog>

    <!-- 回滚确认（含生产 OTP） -->
    <el-dialog v-model="dialog.rollbackVisible" title="确认回滚" width="560px">
      <el-alert
        type="warning"
        :closable="false"
        show-icon
        title="回滚将使用该次上传的历史压缩包，对项目绑定的全部目录重新执行一次部署（含生产环境），并生成新任务、写入审计日志。"
        class="dlg-alert"
      />
      <div class="dlg-info" v-if="selectedHistory">
        回滚目标：<b class="pr-mono">{{ selectedHistory.projectVersion }}</b> · <span class="pr-mono">{{ selectedHistory.packageName }}</span>（{{ formatSize(selectedHistory.packageSize) }}）<br />
        项目：<b>{{ current?.name }}</b> · {{ current?.dirs.length }} 个更新目录（{{ current?.dirs.map((d) => `${envTag(d.serverEnv).label}:${d.path}`).join('、') }}）
      </div>
      <el-input v-if="hasProd" v-model="dialog.otp" maxlength="6" placeholder="6 位动态口令" class="otp-input" />
      <template #footer>
        <el-button @click="dialog.rollbackVisible = false">取消</el-button>
        <el-button type="danger" :loading="dialog.rollbacking" @click="doRollback">确认回滚</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
.ws-page {
  min-height: calc(100vh - 104px);
}

.ws-grid {
  display: grid;
  grid-template-columns: 230px minmax(0, 1fr) 330px;
  grid-template-areas: 'list main hist';
  gap: 16px;
  align-items: stretch;
}

.col-list {
  grid-area: list;
  display: flex;
  /* 栅格项默认 min-width:auto：项目名不换行会按最小内容宽度把列撑开，进而盖住中间列 */
  min-width: 0;
}

.col-list .pr-card {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
}

.col-main {
  grid-area: main;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

/* 最后一张卡撑满剩余高度；顶层项目只剩头部卡片时不撑高 */
.col-main > .pr-card:last-child:not(.head-card) {
  flex: 1;
}

.col-hist {
  grid-area: hist;
  display: flex;
  min-width: 0;
}

.col-hist .pr-card {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
}

.card-title {
  display: flex;
  align-items: center;
  gap: 7px;
  font-size: 14px;
  font-weight: 600;
  margin: 0 0 4px;
}

/* 列表卡片标题栏：左侧标题 + 右侧操作，操作常驻可见、不占项目行空间 */
.list-head {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 6px;
}

.list-head .card-title {
  margin: 0;
  min-width: 0;
}

.list-ops {
  display: flex;
  align-items: center;
  gap: 2px;
  flex-shrink: 0;
  margin-left: auto;
}

.ops-btn {
  width: 24px;
  height: 24px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 0;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: #8b93a3;
  font-size: 14px;
  cursor: pointer;
  transition: background-color 0.15s ease, color 0.15s ease;
}

.ops-btn:hover:not(:disabled) {
  background: #f1f3f8;
  color: var(--pr-brand);
}

.ops-btn.danger:hover:not(:disabled) {
  background: #fdf0f0;
  color: var(--pr-danger);
}

.ops-btn:disabled {
  color: #ccd1da;
  cursor: not-allowed;
}

.card-sub {
  font-size: 12px;
  color: var(--pr-sub);
  margin-bottom: 14px;
}

/* 项目树 */
.proj-items {
  flex: 1;
  min-width: 0;
  /* 预留空状态高度：首个项目创建后卡片高度不塌陷，避免列表区上下跳动 */
  min-height: 130px;
}

.proj-tree :deep(.el-tree-node__content) {
  height: 34px;
  padding-right: 6px;
  margin-bottom: 2px;
  border: 1px solid transparent;
  border-radius: 9px;
  background: #ffffff;
  transition: background-color 0.16s ease, border-color 0.16s ease;
}

.proj-tree :deep(.el-tree-node__content:hover) {
  background: #f4f6fb;
}

.proj-tree :deep(.el-tree-node.is-current > .el-tree-node__content) {
  background: var(--pr-brand-soft);
  border-color: #c9d9ff;
}

/* 树形数据扁平展示：不显示层级缩进与展开箭头，所有行左对齐 */
.proj-tree :deep(.el-tree-node__expand-icon) {
  display: none;
}

.proj-node {
  display: flex;
  align-items: center;
  gap: 9px;
  width: 100%;
  min-width: 0;
  padding-right: 2px;
  font-size: 13px;
}

/* 行首折叠箭头：替换原 8px 圆点，视觉尺寸/位置/颜色一致。
   盒体 20px 用 -6px 外边距压回 8px 占位，既保持行内排布不变，又留出可点的热区。 */
.proj-toggle {
  width: 20px;
  height: 20px;
  margin: -6px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  color: #c3cbd9;
  font-size: 8px;
  cursor: pointer;
}

.proj-toggle.is-leaf {
  cursor: default;
}

.proj-toggle .el-icon {
  transition: transform 0.15s ease;
}

.proj-toggle.expanded .el-icon {
  transform: rotate(90deg);
}

.proj-tree :deep(.el-tree-node.is-current > .el-tree-node__content) .proj-toggle {
  color: var(--pr-brand);
}

/* 分组之间一条浅灰细线：让「上级项目 + 其子项目」成块，仍然不缩进 */
.proj-tree :deep(.el-tree-node__content:has(> .proj-node.group-start)) {
  position: relative;
  margin-top: 10px;
}

.proj-tree :deep(.el-tree-node__content:has(> .proj-node.group-start))::before {
  content: '';
  position: absolute;
  top: -6px;
  left: 2px;
  right: 2px;
  height: 1px;
  background: var(--pr-line);
}

/* 子项目标签：固定尺寸的小灰标，只表达归属，不改变行高与行宽 */
.proj-child-tag {
  flex-shrink: 0;
  height: 15px;
  padding: 0 4px;
  line-height: 15px;
  font-size: 10px;
  color: #7b8496;
  background: #f1f3f8;
  border-radius: 4px;
  /* 与项目名贴紧，和圆点保持默认间距 */
  margin-right: -4px;
}

.proj-name {
  font-weight: 600;
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.list-foot {
  display: flex;
  justify-content: space-between;
  gap: 8px;
  border-top: 1px dashed var(--pr-line);
  margin-top: 12px;
  padding-top: 10px;
  font-size: 11px;
  color: var(--pr-sub);
}

/* 项目头 */
.head-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}

.proj-title {
  font-size: 17px;
  font-weight: 650;
}

.code-tag,
.ver-tag {
  font-family: ui-monospace, Menlo, monospace;
}

.head-right {
  margin-left: auto;
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.member-tag {
  font-size: 12px;
}

.proj-desc {
  margin-top: 8px;
  font-size: 12px;
  color: var(--pr-sub);
}

/* 顶层项目提示：说明为什么这里没有设置与上传入口 */
.proj-tip {
  margin-top: 8px;
  font-size: 12px;
  color: var(--pr-sub);
}

/* 目录 */
.dir-row {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 10px 12px;
  border: 1px solid var(--pr-line);
  border-radius: 10px;
  margin-bottom: 8px;
  background: #fbfcfe;
}

.dir-row:last-of-type {
  margin-bottom: 0;
}

.dir-main {
  min-width: 0;
}

.dir-path {
  font-size: 13px;
  font-weight: 600;
  /* 窄屏下长路径按需换行，避免撑破卡片把内容挤出可视区 */
  overflow-wrap: anywhere;
}

.dir-meta {
  font-size: 12px;
  color: var(--pr-sub);
  margin-top: 3px;
}

/* 部署空间 */
.uploader :deep(.el-upload-dragger) {
  padding: 24px 16px;
  border-radius: 12px;
}

.upload-icon {
  font-size: 34px;
  color: #a9b6d6;
}

.upload-text {
  margin-top: 8px;
  font-size: 14px;
  color: #3d4658;
}

.upload-hint {
  margin-top: 5px;
  font-size: 12px;
  color: #9aa1ae;
}

.pkg-list {
  margin-top: 16px;
}

.pkg-head {
  font-size: 12px;
  color: var(--pr-sub);
  margin-bottom: 8px;
}

.pkg-day {
  margin: 10px 2px 4px;
  font-size: 12px;
  font-weight: 600;
  color: #9aa1ae;
  letter-spacing: 0.4px;
}

.pkg-day-head {
  display: flex;
  align-items: center;
  gap: 4px;
  margin: 10px 2px 4px;
  padding: 2px 0;
  cursor: pointer;
  user-select: none;
  letter-spacing: 0.4px;
}

.pkg-day-head:hover {
  color: var(--pr-text);
}

.pkg-caret {
  font-size: 12px;
  transition: transform 0.2s ease;
}

.pkg-caret.folded {
  transform: rotate(-90deg);
}

.pkg-day-count {
  margin-left: auto;
  font-weight: 400;
  font-size: 11px;
  opacity: 0.75;
}

.pkg-item {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 12px;
  border-radius: 8px;
  cursor: pointer;
  border: 1px solid transparent;
}

.pkg-item:hover {
  background: #f7f9fd;
}

.pkg-item.disabled {
  cursor: not-allowed;
  opacity: 0.6;
}

.pkg-item.active {
  background: var(--pr-brand-soft);
  border-color: #cfdcff;
}

.pkg-name {
  font-size: 13px;
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.pkg-size {
  font-size: 12px;
  color: var(--pr-sub);
}

.pkg-time {
  font-size: 12px;
  color: #9aa1ae;
  white-space: nowrap;
}

.pkg-hash {
  color: #9aa1ae;
}

.staged {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-top: 12px;
  padding: 10px 12px;
  border: 1px solid #c9d9ff;
  background: var(--pr-brand-soft);
  border-radius: 10px;
}

.staged-icon {
  color: var(--pr-brand);
  font-size: 18px;
}

.staged-main {
  min-width: 0;
  flex: 1;
}

.staged-name {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  font-size: 13px;
  font-weight: 600;
  word-break: break-all;
}

.staged-progress {
  margin-top: 7px;
}

.staged-pct {
  display: block;
  margin-top: 3px;
  font-size: 11px;
  color: var(--pr-brand);
}

.staged-meta {
  font-size: 11px;
  color: #5b6474;
  margin-top: 2px;
}

.publish-alert {
  margin-top: 12px;
  border-radius: 10px;
}

.publish-result-line {
  font-size: 13px;
  margin-top: 4px;
}

.publish-result-tip {
  font-size: 12px;
  color: var(--pr-sub);
  margin-top: 4px;
}

.script-pick {
  display: flex;
  gap: 12px;
  margin-top: 14px;
  flex-wrap: wrap;
}

.sp-item {
  flex: 1;
  min-width: 220px;
  display: flex;
  align-items: center;
  gap: 8px;
}

.sp-label {
  font-size: 12px;
  color: var(--pr-sub);
  white-space: nowrap;
}

.sp-item :deep(.el-select) {
  flex: 1;
}

.script-hint {
  margin-top: 6px;
  font-size: 12px;
  color: #9aa1ae;
}

.pub-bar {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  margin-top: 14px;
  flex-wrap: wrap;
}

.pub-summary {
  font-size: 12px;
  color: var(--pr-sub);
}

/* 执行步骤节点 */
.flow-card {
  margin-top: 12px;
  padding: 10px 12px;
  border: 1px solid #e3e9f5;
  background: #fbfcff;
  border-radius: 10px;
}

.flow-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}

.flow-title {
  font-size: 12px;
  font-weight: 600;
  color: #3d4a5c;
}

.flow-sub {
  font-size: 11px;
  color: #9aa1ae;
}

.flow-nodes {
  display: flex;
  align-items: flex-start;
}

.flow-node {
  flex: 1 1 0;
  min-width: 0;
  display: flex;
  align-items: flex-start;
  gap: 6px;
}

.flow-dot {
  flex: none;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  font-size: 11px;
  font-weight: 600;
  color: #8a93a5;
  background: #eef1f7;
  border: 1px solid #d9dfea;
  box-sizing: border-box;
}

.flow-dot .el-icon {
  font-size: 12px;
}

.flow-text {
  min-width: 0;
  flex: 1;
}

.flow-label {
  font-size: 12px;
  font-weight: 600;
  color: #5b6474;
  line-height: 18px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.flow-detail {
  font-size: 10px;
  color: #9aa1ae;
  line-height: 1.4;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.flow-link {
  flex: 0 0 14px;
  height: 2px;
  margin: 8px 4px 0;
  border-radius: 1px;
  background: #dfe4ee;
}

.flow-link.done {
  background: var(--el-color-success);
}

.flow-node.running .flow-dot {
  color: #fff;
  background: var(--pr-brand);
  border-color: var(--pr-brand);
}

.flow-node.running .flow-label,
.flow-node.running .flow-detail {
  color: var(--pr-brand);
}

.flow-node.success .flow-dot {
  color: #fff;
  background: var(--el-color-success);
  border-color: var(--el-color-success);
}

.flow-node.failed .flow-dot {
  color: #fff;
  background: var(--el-color-danger);
  border-color: var(--el-color-danger);
}

.flow-node.failed .flow-label,
.flow-node.failed .flow-detail {
  color: var(--el-color-danger);
}

.flow-node.canceled .flow-dot {
  color: #fff;
  background: #9aa1ae;
  border-color: #9aa1ae;
}

.flow-node.canceled .flow-label {
  color: #8a93a5;
}

.flow-node.skipped .flow-dot {
  border-style: dashed;
  background: transparent;
  color: #b3bac7;
}

.flow-node.skipped .flow-label,
.flow-node.skipped .flow-detail {
  color: #b3bac7;
}

.flow-spin {
  animation: flow-spin 1s linear infinite;
}

@keyframes flow-spin {
  to {
    transform: rotate(360deg);
  }
}

/* 批次进度 */
.batch {
  margin-top: 14px;
  border: 1px solid #c9d9ff;
  background: #f7faff;
  border-radius: 10px;
  padding: 12px 14px;
}

.batch-head {
  display: flex;
  justify-content: space-between;
  font-size: 12px;
  color: #3d4a5c;
  margin-bottom: 10px;
}

.batch-ver {
  color: var(--pr-brand);
  font-weight: 600;
}

.batch-task {
  margin-bottom: 10px;
}

.batch-task:last-child {
  margin-bottom: 0;
}

.bt-line {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 5px;
  font-size: 12px;
}

.bt-path {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: #4b5563;
}

.bt-pct {
  color: var(--pr-sub);
  font-variant-numeric: tabular-nums;
}

.bt-msg {
  font-size: 11px;
  color: #9aa1ae;
  margin-top: 3px;
}

/* 批次任务阶段节点 */
.tf-row {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 3px 0;
  margin: 0 0 6px;
}

.tf-node {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: 11px;
  color: #8a93a5;
  white-space: nowrap;
}

.tf-dot {
  width: 14px;
  height: 14px;
  border-radius: 50%;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  font-size: 9px;
  color: #8a93a5;
  background: #eef1f7;
  border: 1px solid #d9dfea;
  box-sizing: border-box;
}

.tf-dot .el-icon {
  font-size: 10px;
}

.tf-dash {
  line-height: 1;
}

.tf-link {
  width: 12px;
  height: 1px;
  margin: 0 3px;
  background: #dfe4ee;
}

.tf-link.done {
  background: var(--el-color-success);
}

.tf-node.running {
  color: var(--pr-brand);
  font-weight: 600;
}

.tf-node.running .tf-dot {
  color: #fff;
  background: var(--pr-brand);
  border-color: var(--pr-brand);
}

.tf-node.success {
  color: #5b8a67;
}

.tf-node.success .tf-dot {
  color: #fff;
  background: var(--el-color-success);
  border-color: var(--el-color-success);
}

.tf-node.failed {
  color: var(--el-color-danger);
  font-weight: 600;
}

.tf-node.failed .tf-dot {
  color: #fff;
  background: var(--el-color-danger);
  border-color: var(--el-color-danger);
}

.tf-node.canceled .tf-dot {
  color: #fff;
  background: #9aa1ae;
  border-color: #9aa1ae;
}

.tf-node.skipped {
  color: #b3bac7;
}

.tf-node.skipped .tf-dot {
  border-style: dashed;
  background: transparent;
  color: #b3bac7;
}

/* 历史 */
.hist-hint {
  font-size: 12px;
  color: var(--pr-sub);
  background: #f4f6fb;
  border-radius: 8px;
  padding: 8px 10px;
  margin-bottom: 10px;
  line-height: 1.6;
}

.hist-rows {
  flex: 1;
}

.hist-row {
  padding: 10px 12px;
  border: 1px solid transparent;
  border-radius: 10px;
  cursor: pointer;
  margin-bottom: 4px;
}

.hist-row:hover {
  background: #f4f6fb;
}

.hist-row.active {
  background: var(--pr-brand-soft);
  border-color: #c9d9ff;
}

.hist-line1 {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.hist-ver {
  font-weight: 650;
  font-size: 13px;
}

.hist-time {
  margin-left: auto;
  font-size: 11px;
  color: #9aa1ae;
}

.hist-pkg {
  font-size: 12px;
  color: var(--pr-sub);
  margin-top: 3px;
  word-break: break-all;
}

.hist-meta {
  font-size: 11px;
  color: #9aa1ae;
  margin-top: 3px;
}

.hist-remark {
  font-size: 11px;
  color: #b03030;
  margin-top: 3px;
}

.hist-foot {
  display: flex;
  align-items: center;
  gap: 10px;
  border-top: 1px dashed var(--pr-line);
  padding-top: 12px;
  margin-top: 8px;
  font-size: 12px;
  color: var(--pr-sub);
  flex-wrap: wrap;
}

.hist-foot b {
  color: var(--pr-text, #1f2430);
}

.muted-foot {
  display: block;
}

/* 弹窗 */
.form-tip {
  font-size: 12px;
  color: var(--pr-sub);
  margin-top: 4px;
  line-height: 1.6;
}

.policy {
  display: flex;
  gap: 18px;
  align-items: center;
  flex-wrap: wrap;
}

.policy-keep {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
}

.del-btn {
  margin-right: auto;
}

.dlg-alert {
  border-radius: 10px;
  margin-bottom: 14px;
}

.dlg-info {
  font-size: 13px;
  line-height: 1.9;
  margin-bottom: 12px;
  word-break: break-all;
}

.dlg-progress {
  margin-bottom: 12px;
}

.dlg-progress-text {
  display: block;
  margin-top: 4px;
  font-size: 12px;
  color: var(--pr-sub);
}

.otp-input {
  max-width: 240px;
}

.otp-input :deep(input) {
  letter-spacing: 6px;
  font-family: ui-monospace, monospace;
}

@media (max-width: 1450px) {
  .ws-grid {
    grid-template-columns: 220px minmax(0, 1fr);
    grid-template-areas: 'list main' 'hist hist';
  }
}

@media (max-width: 900px) {
  .ws-grid {
    grid-template-columns: minmax(0, 1fr);
    grid-template-areas: 'list' 'main' 'hist';
  }
}
</style>
