<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  ArrowDown,
  CopyDocument,
  EditPen,
  Grid as GridIcon,
  Plus,
  Refresh,
  Search,
  Tickets,
  VideoPlay,
} from '@element-plus/icons-vue'
import {
  databaseApi,
  type DatabaseBatchResult,
  type DatabaseChanges,
  type DatabaseColumn,
  type DatabaseConnection,
  type DatabaseDialect,
  type DatabaseQueryResult,
  type DatabaseStatementOutcome,
  type DatabaseStatementSet,
} from '@/api'

interface GridRow {
  key: number
  cells: (string | null)[]
  originCells: (string | null)[] | null
  rawOrigin: unknown[] | null
  isNew: boolean
  deleted: boolean
}

interface ResultSlot {
  outcome: DatabaseStatementOutcome
  gridRows: GridRow[]
  sort: { colIndex: number; order: 'asc' | 'desc' } | null
  filterText: string
  page: number
}

interface GridSelection {
  slotIndex: number
  anchorRowKey: number
  focusRowKey: number
  anchorCol: number
  focusCol: number
}

type ExecMode = 'sequential' | 'parallel'

interface SqlSection {
  kind: keyof DatabaseStatementSet
  label: string
  items: string[]
}

type SuggestionKind = 'keyword' | 'table' | 'column' | 'schema'

interface SqlSuggestion {
  label: string
  kind: SuggestionKind
  detail?: string
}

interface TableRef {
  schema: string
  table: string
  alias: string
}

type DotContext =
  | { type: 'tables'; schema: string }
  | { type: 'columns'; schema: string; table: string }

const LIMIT_OPTIONS = [100, 200, 500, 1000]
const PAGE_SIZE_OPTIONS = [100, 200, 500, 1000]
const DEFAULT_PAGE_SIZE = 500
const DEFAULT_EDITOR_RATIO = 0.36
const MIN_EDITOR_RATIO = 0.18
const MAX_EDITOR_RATIO = 0.72
const SPLIT_HANDLE_HEIGHT = 12
const WORKSPACE_STORAGE_KEY = 'packrun.databases.workspace'
const KIND_LABELS: Record<string, string> = { update: 'UPDATE', insert: 'INSERT', delete: 'DELETE' }
const GROUP_BY_KIND: Record<string, keyof DatabaseStatementSet> = {
  update: 'updates',
  insert: 'inserts',
  delete: 'deletes',
}

// SQL 关键字/函数列表：同时用于语法高亮与输入自动提示
const SQL_KEYWORDS = [
  'SELECT', 'FROM', 'WHERE', 'AND', 'OR', 'NOT', 'IN', 'IS', 'NULL', 'LIKE', 'BETWEEN',
  'EXISTS', 'AS', 'DISTINCT', 'ORDER', 'BY', 'ASC', 'DESC', 'GROUP', 'HAVING', 'LIMIT',
  'OFFSET', 'UNION', 'ALL', 'JOIN', 'INNER', 'LEFT', 'RIGHT', 'FULL', 'OUTER', 'CROSS',
  'ON', 'USING', 'INSERT', 'INTO', 'VALUES', 'UPDATE', 'SET', 'DELETE', 'CREATE', 'ALTER',
  'DROP', 'TABLE', 'DATABASE', 'INDEX', 'VIEW', 'PRIMARY', 'KEY', 'FOREIGN', 'REFERENCES',
  'UNIQUE', 'DEFAULT', 'AUTO_INCREMENT', 'INT', 'BIGINT', 'SMALLINT', 'TINYINT', 'VARCHAR',
  'CHAR', 'TEXT', 'LONGTEXT', 'DATE', 'DATETIME', 'TIMESTAMP', 'DECIMAL', 'FLOAT', 'DOUBLE',
  'BOOLEAN', 'BLOB', 'JSON', 'IF', 'CASE', 'WHEN', 'THEN', 'ELSE', 'END', 'COUNT', 'SUM',
  'AVG', 'MAX', 'MIN', 'NOW', 'SHOW', 'DATABASES', 'TABLES', 'DESCRIBE', 'EXPLAIN', 'USE',
  'TRUNCATE', 'REPLACE', 'GRANT', 'REVOKE', 'BEGIN', 'COMMIT', 'ROLLBACK', 'START',
  'TRANSACTION', 'FOR', 'LOCK', 'SHARE', 'MODE', 'WITH', 'RECURSIVE', 'OVER', 'PARTITION',
  'WINDOW', 'CAST', 'CONVERT', 'COALESCE', 'IFNULL', 'CONCAT', 'SUBSTRING', 'TRIM', 'LENGTH',
  'ROUND', 'FLOOR', 'CEIL', 'ABS', 'TRUE', 'FALSE', 'INTERVAL', 'REGEXP', 'RLIKE',
  'TOP', 'ROWNUM', 'ROWID', 'FETCH', 'FIRST', 'NEXT', 'ROWS', 'ONLY', 'DUAL', 'NVL', 'NVL2',
  'DECODE', 'SYSDATE', 'SYSTIMESTAMP', 'MERGE', 'SEQUENCE', 'NEXTVAL', 'CURRVAL', 'IDENTITY',
  'OUTPUT', 'INSERTED', 'DELETED', 'VARCHAR2', 'NVARCHAR2', 'NUMBER', 'CLOB', 'NCLOB', 'NVARCHAR',
  'DATETIME2', 'DATETIMEOFFSET', 'SMALLDATETIME', 'UNIQUEIDENTIFIER', 'ROWVERSION', 'VARCHAR',
  'NVARCHAR', 'TINYINT', 'SMALLINT', 'MEDIUMTEXT', 'LONGTEXT', 'MEDIUMBLOB', 'LONGBLOB', 'COLLATE',
]
const SQL_KEYWORD_SET = new Set(SQL_KEYWORDS)
const SUGGESTION_LIMIT = 12

// ---------- 数据库方言（连接类型 / 标识符引用 / 分页语法） ----------

interface DialectMeta {
  value: DatabaseDialect
  label: string
  defaultPort: number
  databaseLabel: string
  databasePlaceholder: string
  usernamePlaceholder: string
  quoteOpen: string
  quoteClose: string
}

const DIALECTS: DialectMeta[] = [
  {
    value: 'mysql',
    label: 'MySQL',
    defaultPort: 3306,
    databaseLabel: '默认数据库',
    databasePlaceholder: '选填，例如 app_db',
    usernamePlaceholder: 'root',
    quoteOpen: '`',
    quoteClose: '`',
  },
  {
    value: 'postgres',
    label: 'PostgreSQL',
    defaultPort: 5432,
    databaseLabel: '默认数据库',
    databasePlaceholder: '选填，例如 postgres',
    usernamePlaceholder: 'postgres',
    quoteOpen: '"',
    quoteClose: '"',
  },
  {
    value: 'oracle',
    label: 'Oracle',
    defaultPort: 1521,
    databaseLabel: '服务名',
    databasePlaceholder: '例如 ORCL / XEPDB1',
    usernamePlaceholder: 'scott',
    quoteOpen: '"',
    quoteClose: '"',
  },
  {
    value: 'dm',
    label: '达梦',
    defaultPort: 5236,
    databaseLabel: '默认模式',
    databasePlaceholder: '选填，例如 SYSDBA 或 APP',
    usernamePlaceholder: 'SYSDBA',
    quoteOpen: '"',
    quoteClose: '"',
  },
  {
    value: 'sqlserver',
    label: 'SQL Server',
    defaultPort: 1433,
    databaseLabel: '默认数据库',
    databasePlaceholder: '选填，例如 master',
    usernamePlaceholder: 'sa',
    quoteOpen: '[',
    quoteClose: ']',
  },
]

const DIALECT_PORT_SET = new Set(DIALECTS.map((d) => d.defaultPort))

function normalizeDialect(type?: string | null): DatabaseDialect {
  const t = (type || '').trim().toLowerCase()
  if (t === 'postgres' || t === 'postgresql' || t === 'pg') return 'postgres'
  if (t === 'oracle' || t === 'ora' || t === 'orcl') return 'oracle'
  if (t === 'dm' || t === 'dm7' || t === 'dm8' || t === 'dameng' || t === '达梦') return 'dm'
  if (t === 'sqlserver' || t === 'mssql' || t === 'sql_server' || t === 'sql-server' || t === 'sqlsrv') {
    return 'sqlserver'
  }
  return 'mysql'
}

function dialectMeta(type?: string | null): DialectMeta {
  const normalized = normalizeDialect(type)
  return DIALECTS.find((d) => d.value === normalized) || DIALECTS[0]!
}

function dialectLabel(type?: string | null): string {
  return dialectMeta(type).label
}

function quoteIdentifier(dialect: DatabaseDialect, name: string): string {
  const meta = dialectMeta(dialect)
  return `${meta.quoteOpen}${name.split(meta.quoteClose).join(meta.quoteClose + meta.quoteClose)}${meta.quoteClose}`
}

function quoteSqlIdent(name: string): string {
  return quoteIdentifier(activeDialect(), name)
}

// ---------- 连接与库表状态 ----------

const connections = ref<DatabaseConnection[]>([])
const loadingConnections = ref(false)
const activeConn = ref<DatabaseConnection | null>(null)
const testingId = ref<number | null>(null)

const schemas = ref<string[]>([])
const activeSchema = ref('')
const tables = ref<string[]>([])
const tableFilter = ref('')
const loadingTables = ref(false)

// ---------- SQL 编辑器状态 ----------

const sqlText = ref('')
const textareaRef = ref<HTMLTextAreaElement | null>(null)
const highlightRef = ref<HTMLElement | null>(null)
const editorShellRef = ref<HTMLElement | null>(null)
const suggestions = ref<SqlSuggestion[]>([])
const suggestionIndex = ref(0)
const suggestionPos = ref({ top: 0, left: 0 })
const suggestionRange = ref<{ start: number; end: number } | null>(null)

// 库表字段补全缓存：键为 schema + table，按当前连接重置
const tableColumnsCache = reactive<Record<string, DatabaseColumn[]>>({})
const schemaTablesCache = reactive<Record<string, string[]>>({})
const loadingColumnKeys = new Set<string>()
const loadingSchemaKeys = new Set<string>()

// ---------- 查询与结果状态 ----------

const limit = ref(500)
const execMode = ref<ExecMode>('sequential')
let activeAbort: AbortController | null = null
const executing = ref(false)
const errorMsg = ref('')
const batchResult = ref<DatabaseBatchResult | null>(null)
const slots = ref<ResultSlot[]>([])
const activeSlotIndex = ref(0)
const editing = ref<{ slotIndex: number; rowKey: number; colIndex: number } | null>(null)
const editValue = ref('')
let rowKeySeq = 0

// 结果网格：排序 / 筛选 / 分页 / 单元格选区 / 长文本查看
const pageSize = ref(DEFAULT_PAGE_SIZE)
const selection = ref<GridSelection | null>(null)
const gridWrapRef = ref<HTMLDivElement | null>(null)
const tableRef = ref<any>(null)
const cellViewer = reactive({ visible: false, title: '', value: '', pretty: false })

// ---------- 编辑区 / 结果区 工作区布局 ----------

type WorkspaceMode = 'split' | 'editor' | 'result'

const workspaceRef = ref<HTMLElement | null>(null)
const splitHandleRef = ref<HTMLElement | null>(null)
const workspaceMode = ref<WorkspaceMode>('split')
const editorRatio = ref(DEFAULT_EDITOR_RATIO)
const resizing = ref(false)
let resizeStartY = 0
let resizeStartRatio = DEFAULT_EDITOR_RATIO
let resizeTrackHeight = 1

const WORKSPACE_MODES: { value: WorkspaceMode; label: string; hint: string }[] = [
  { value: 'split', label: '分栏', hint: '上下分栏：拖拽中间分隔条调整 SQL 编辑区与结果区高度' },
  { value: 'editor', label: '编辑', hint: '扩大 SQL 编辑区，专注编写语句' },
  { value: 'result', label: '结果', hint: '扩大查询结果区，专注浏览数据' },
]

function clampEditorRatio(ratio: number): number {
  return Math.min(MAX_EDITOR_RATIO, Math.max(MIN_EDITOR_RATIO, ratio))
}

function loadWorkspacePrefs() {
  try {
    const raw = localStorage.getItem(WORKSPACE_STORAGE_KEY)
    if (!raw) return
    const parsed = JSON.parse(raw)
    if (parsed?.mode === 'split' || parsed?.mode === 'editor' || parsed?.mode === 'result') {
      workspaceMode.value = parsed.mode
    }
    if (typeof parsed?.ratio === 'number' && Number.isFinite(parsed.ratio)) {
      editorRatio.value = clampEditorRatio(parsed.ratio)
    }
  } catch {
    /* 忽略本地布局偏好读取失败 */
  }
}

function saveWorkspacePrefs() {
  try {
    localStorage.setItem(
      WORKSPACE_STORAGE_KEY,
      JSON.stringify({ mode: workspaceMode.value, ratio: editorRatio.value }),
    )
  } catch {
    /* 忽略本地布局偏好保存失败 */
  }
}

function setWorkspaceMode(mode: WorkspaceMode) {
  workspaceMode.value = mode
}

function resetEditorRatio() {
  editorRatio.value = DEFAULT_EDITOR_RATIO
}

const workspaceStyle = computed(() => ({
  '--editor-pct': `${(editorRatio.value * 100).toFixed(2)}%`,
}))

function onSplitPointerDown(e: PointerEvent) {
  if (workspaceMode.value !== 'split' || e.button !== 0) return
  const ws = workspaceRef.value
  if (!ws) return
  e.preventDefault()
  resizing.value = true
  resizeStartY = e.clientY
  resizeStartRatio = editorRatio.value
  resizeTrackHeight = Math.max(1, ws.getBoundingClientRect().height - SPLIT_HANDLE_HEIGHT)
  try {
    ;(e.currentTarget as HTMLElement).setPointerCapture?.(e.pointerId)
  } catch {
    /* 某些环境不支持 pointer capture，退化为普通事件 */
  }
  document.body.style.cursor = 'row-resize'
  document.body.style.userSelect = 'none'
}

function onSplitPointerMove(e: PointerEvent) {
  if (!resizing.value) return
  const delta = e.clientY - resizeStartY
  editorRatio.value = clampEditorRatio(resizeStartRatio + delta / resizeTrackHeight)
}

function stopSplitResize(e?: PointerEvent) {
  if (!resizing.value) return
  resizing.value = false
  document.body.style.cursor = ''
  document.body.style.userSelect = ''
  if (e) {
    try {
      ;(e.currentTarget as HTMLElement).releasePointerCapture?.(e.pointerId)
    } catch {
      /* 忽略未捕获的指针 */
    }
  }
}

function onSplitKeydown(e: KeyboardEvent) {
  if (workspaceMode.value !== 'split') return
  const step = 0.03
  if (e.key === 'ArrowUp') {
    e.preventDefault()
    editorRatio.value = clampEditorRatio(editorRatio.value - step)
  } else if (e.key === 'ArrowDown') {
    e.preventDefault()
    editorRatio.value = clampEditorRatio(editorRatio.value + step)
  } else if (e.key === 'Home') {
    e.preventDefault()
    resetEditorRatio()
  }
}

watch([workspaceMode, editorRatio], saveWorkspacePrefs)

const saving = ref(false)
const previewing = ref(false)
const sqlDialogVisible = ref(false)
const sqlPreviewSet = ref<DatabaseStatementSet | null>(null)

// ---------- 连接弹窗 ----------

const dialog = reactive({
  visible: false,
  saving: false,
  testing: false,
  hasSavedPassword: false,
  testResult: '',
  form: {
    id: 0,
    name: '',
    type: 'mysql' as DatabaseDialect,
    host: '',
    port: 3306,
    username: '',
    password: '',
    database: '',
    remark: '',
  },
})

const filteredTables = computed(() => {
  const kw = tableFilter.value.trim().toLowerCase()
  if (!kw) return tables.value
  return tables.value.filter((t) => t.toLowerCase().includes(kw))
})

const activeSlot = computed<ResultSlot | null>(() => slots.value[activeSlotIndex.value] ?? null)
const activeResult = computed<DatabaseQueryResult | null>(() => activeSlot.value?.outcome.result ?? null)
const activeDialectMeta = computed(() => dialectMeta(activeConn.value?.type))
const currentDialogMeta = computed(() => dialectMeta(dialog.form.type))

function activeDialect(): DatabaseDialect {
  return normalizeDialect(activeConn.value?.type)
}

const activeFilter = computed({
  get: () => activeSlot.value?.filterText ?? '',
  set: (value: string) => {
    const slot = activeSlot.value
    if (!slot) return
    slot.filterText = value
    slot.page = 1
    selection.value = null
  },
})

function compareCellValues(a: string | null, b: string | null): number {
  if (a === null && b === null) return 0
  if (a === null) return 1
  if (b === null) return -1
  const na = Number(a)
  const nb = Number(b)
  if (a.trim() !== '' && b.trim() !== '' && !Number.isNaN(na) && !Number.isNaN(nb)) return na - nb
  return a.localeCompare(b, 'zh-CN', { numeric: true, sensitivity: 'base' })
}

function compareGridRows(a: GridRow, b: GridRow, colIndex: number, order: 'asc' | 'desc'): number {
  const va = a.cells[colIndex] ?? null
  const vb = b.cells[colIndex] ?? null
  if (va === null && vb === null) return 0
  if (va === null) return 1
  if (vb === null) return -1
  const cmp = compareCellValues(va, vb)
  return order === 'asc' ? cmp : -cmp
}

const activeProcessedRows = computed<GridRow[]>(() => {
  const slot = activeSlot.value
  if (!slot) return []
  let rows = slot.gridRows.slice()
  const kw = slot.filterText.trim().toLowerCase()
  if (kw) {
    rows = rows.filter(
      (row) => row.isNew || row.cells.some((cell) => (cell ?? '').toLowerCase().includes(kw)),
    )
  }
  const sort = slot.sort
  if (sort) {
    const existing = rows.filter((r) => !r.isNew)
    const newRows = rows.filter((r) => r.isNew)
    existing.sort((a, b) => compareGridRows(a, b, sort.colIndex, sort.order))
    rows = [...existing, ...newRows]
  }
  return rows
})

const totalPages = computed(() => Math.max(1, Math.ceil(activeProcessedRows.value.length / pageSize.value)))

const currentPage = computed({
  get: () => {
    const slot = activeSlot.value
    if (!slot) return 1
    return Math.min(Math.max(1, slot.page), totalPages.value)
  },
  set: (page: number) => {
    const slot = activeSlot.value
    if (!slot) return
    slot.page = page
    selection.value = null
  },
})

const pagedRows = computed<GridRow[]>(() => {
  const start = (currentPage.value - 1) * pageSize.value
  return activeProcessedRows.value.slice(start, start + pageSize.value)
})

const pageRangeStart = computed(() =>
  activeProcessedRows.value.length === 0 ? 0 : (currentPage.value - 1) * pageSize.value + 1,
)
const pageRangeEnd = computed(() =>
  Math.min(activeProcessedRows.value.length, currentPage.value * pageSize.value),
)

function scrollGridToTop() {
  nextTick(() => {
    const wrap = gridWrapRef.value?.querySelector('.el-scrollbar__wrap') as HTMLElement | null
    if (wrap) wrap.scrollTop = 0
    if (gridWrapRef.value) gridWrapRef.value.scrollTop = 0
    tableRef.value?.setScrollTop?.(0)
  })
}

watch([currentPage, activeSlotIndex, () => activeSlot.value?.filterText], scrollGridToTop)

function getSelectionBounds() {
  const sel = selection.value
  if (!sel || sel.slotIndex !== activeSlotIndex.value) return null
  const rows = activeProcessedRows.value
  const i1 = rows.findIndex((r) => r.key === sel.anchorRowKey)
  const i2 = rows.findIndex((r) => r.key === sel.focusRowKey)
  if (i1 < 0 || i2 < 0) return null
  const rStart = Math.min(i1, i2)
  const rEnd = Math.max(i1, i2)
  return {
    rows: rows.slice(rStart, rEnd + 1),
    startRowIndex: rStart,
    cStart: Math.min(sel.anchorCol, sel.focusCol),
    cEnd: Math.max(sel.anchorCol, sel.focusCol),
  }
}

const selectedCells = computed<Set<string>>(() => {
  const bounds = getSelectionBounds()
  const set = new Set<string>()
  if (!bounds) return set
  for (const row of bounds.rows) {
    for (let c = bounds.cStart; c <= bounds.cEnd; c++) set.add(`${row.key}:${c}`)
  }
  return set
})

const highlightedSQL = computed(() => highlightSQL(sqlText.value, activeDialect()))

const hasChanges = computed(() => {
  const slot = activeSlot.value
  if (!slot) return false
  return slot.gridRows.some((row) => {
    if (row.isNew) return !row.deleted && isRowDirty(row)
    return row.deleted || isRowDirty(row)
  })
})

const sqlSections = computed<SqlSection[]>(() => {
  const set = sqlPreviewSet.value
  return [
    { kind: 'updates', label: 'UPDATE', items: set?.updates || [] },
    { kind: 'inserts', label: 'INSERT', items: set?.inserts || [] },
    { kind: 'deletes', label: 'DELETE', items: set?.deletes || [] },
  ]
})

// ---------- 加载连接 / 库表 ----------

async function loadConnections() {
  loadingConnections.value = true
  try {
    const list = await databaseApi.list()
    connections.value = list || []
    if (activeConn.value) {
      const refreshed = connections.value.find((c) => c.id === activeConn.value?.id)
      if (refreshed) activeConn.value = refreshed
      else resetWorkspace()
    }
  } catch (e: any) {
    ElMessage.error(e?.message || '加载数据库连接失败')
  } finally {
    loadingConnections.value = false
  }
}

function clearResults() {
  errorMsg.value = ''
  batchResult.value = null
  slots.value = []
  activeSlotIndex.value = 0
  editing.value = null
  selection.value = null
  cellViewer.visible = false
  sqlDialogVisible.value = false
  sqlPreviewSet.value = null
}

function clearAutocompleteCaches() {
  for (const k of Object.keys(tableColumnsCache)) delete tableColumnsCache[k]
  for (const k of Object.keys(schemaTablesCache)) delete schemaTablesCache[k]
  loadingColumnKeys.clear()
  loadingSchemaKeys.clear()
}

function resetWorkspace() {
  activeConn.value = null
  schemas.value = []
  activeSchema.value = ''
  tables.value = []
  tableFilter.value = ''
  clearResults()
  clearAutocompleteCaches()
  sqlText.value = ''
  closeSuggestions()
}

async function selectConnection(conn: DatabaseConnection) {
  activeConn.value = conn
  schemas.value = []
  activeSchema.value = ''
  tables.value = []
  tableFilter.value = ''
  clearResults()
  clearAutocompleteCaches()
  await loadSchemas()
}

async function loadSchemas() {
  const conn = activeConn.value
  if (!conn) return
  try {
    const list = await databaseApi.schemas(conn.id)
    if (activeConn.value?.id !== conn.id) return
    schemas.value = list || []
    if (conn.database && schemas.value.includes(conn.database)) {
      activeSchema.value = conn.database
    } else {
      activeSchema.value = schemas.value[0] || ''
    }
    if (activeSchema.value) {
      await loadTables()
    } else {
      tables.value = []
    }
  } catch (e: any) {
    if (activeConn.value?.id !== conn.id) return
    schemas.value = []
    activeSchema.value = ''
    tables.value = []
    ElMessage.error(e?.message || '加载数据库列表失败')
  }
}

async function loadTables() {
  const conn = activeConn.value
  const schema = activeSchema.value
  if (!conn || !schema) {
    tables.value = []
    return
  }
  loadingTables.value = true
  try {
    const list = await databaseApi.tables(conn.id, schema)
    if (activeConn.value?.id !== conn.id || activeSchema.value !== schema) return
    tables.value = list || []
    schemaTablesCache[canonicalSchemaName(schema)] = tables.value
    refreshSuggestionsIfFocused()
  } catch (e: any) {
    tables.value = []
    ElMessage.error(e?.message || '加载数据表失败')
  } finally {
    loadingTables.value = false
  }
}

function onSchemaChange() {
  tables.value = []
  tableFilter.value = ''
  loadTables()
}

function buildTablePreviewSql(table: string): string {
  const dialect = activeDialect()
  const n = limit.value
  const tableIdent = quoteIdentifier(dialect, table)
  // SQL Server 通过连接串切换数据库；其它数据库显式带上当前模式/库，避免 Oracle 选库后未切换 CURRENT_SCHEMA。
  const qualified =
    dialect !== 'sqlserver' && activeSchema.value
      ? `${quoteIdentifier(dialect, activeSchema.value)}.${tableIdent}`
      : tableIdent
  switch (dialect) {
    case 'oracle':
      return `SELECT * FROM ${qualified} WHERE ROWNUM <= ${n}`
    case 'sqlserver':
      return `SELECT TOP (${n}) * FROM ${qualified}`
    case 'dm':
    case 'postgres':
    case 'mysql':
    default:
      return `SELECT * FROM ${qualified} LIMIT ${n}`
  }
}

async function openTable(table: string) {
  setEditorText(buildTablePreviewSql(table))
  await executeQuery()
}

// ---------- 连接操作 ----------

async function testConnection(conn: DatabaseConnection) {
  testingId.value = conn.id
  try {
    const r = await databaseApi.test(conn.id)
    ElMessage.success(`连接成功：${dialectLabel(conn.type)} ${r.version}（${r.elapsedMs} ms）`)
  } catch (e: any) {
    ElMessage.error(e?.message || '连接测试失败')
  } finally {
    testingId.value = null
  }
}

function openCreate() {
  dialog.form = {
    id: 0,
    name: '',
    type: 'mysql',
    host: '',
    port: 3306,
    username: '',
    password: '',
    database: '',
    remark: '',
  }
  dialog.hasSavedPassword = false
  dialog.testResult = ''
  dialog.visible = true
}

function openEdit(conn: DatabaseConnection) {
  const type = normalizeDialect(conn.type)
  dialog.form = {
    id: conn.id,
    name: conn.name,
    type,
    host: conn.host,
    port: conn.port || dialectMeta(type).defaultPort,
    username: conn.username,
    password: '',
    database: conn.database || '',
    remark: conn.remark || '',
  }
  dialog.hasSavedPassword = conn.hasPassword
  dialog.testResult = ''
  dialog.visible = true
}

function onDialogTypeChange() {
  // 端口仍是某个数据库的默认端口（或为空）时，切换类型后自动带出该类型默认端口；自定义端口保持不变。
  if (!dialog.form.port || DIALECT_PORT_SET.has(Number(dialog.form.port))) {
    dialog.form.port = currentDialogMeta.value.defaultPort
  }
  dialog.testResult = ''
}

function validateDialog(): string {
  const f = dialog.form
  if (!f.name.trim()) return '请填写连接名称'
  if (!f.host.trim()) return '请填写主机地址'
  if (!f.port || f.port < 1 || f.port > 65535) return '端口必须在 1-65535 之间'
  if (!f.username.trim()) return '请填写用户名'
  return ''
}

function dialogPayload(): Record<string, unknown> {
  const f = dialog.form
  return {
    name: f.name.trim(),
    type: normalizeDialect(f.type),
    host: f.host.trim(),
    port: f.port,
    username: f.username.trim(),
    password: f.password,
    database: f.database.trim(),
    remark: f.remark.trim(),
  }
}

async function saveConnection() {
  const msg = validateDialog()
  if (msg) {
    ElMessage.warning(msg)
    return
  }
  dialog.saving = true
  try {
    const payload = dialogPayload()
    if (dialog.form.id) {
      const updated = await databaseApi.update(dialog.form.id, payload)
      ElMessage.success('已更新数据库连接')
      if (activeConn.value?.id === updated.id) activeConn.value = updated
    } else {
      await databaseApi.create(payload)
      ElMessage.success('已新增数据库连接')
    }
    dialog.visible = false
    await loadConnections()
  } catch (e: any) {
    ElMessage.error(e?.message || '保存失败')
  } finally {
    dialog.saving = false
  }
}

async function testDialogConnection() {
  const msg = validateDialog()
  if (msg) {
    ElMessage.warning(msg)
    return
  }
  dialog.testing = true
  dialog.testResult = ''
  try {
    const payload = dialogPayload()
    const r = dialog.form.id
      ? await databaseApi.test(dialog.form.id)
      : await databaseApi.testConfig(payload)
    dialog.testResult = `连接成功：${dialectLabel(dialog.form.type)} ${r.version} · 耗时 ${r.elapsedMs} ms`
    ElMessage.success('连接测试成功')
  } catch (e: any) {
    ElMessage.error(e?.message || '连接测试失败')
  } finally {
    dialog.testing = false
  }
}

async function removeConnection(conn: DatabaseConnection) {
  try {
    await ElMessageBox.confirm(`确认删除数据库连接「${conn.name}」？`, '删除确认', { type: 'warning' })
  } catch {
    return
  }
  try {
    await databaseApi.remove(conn.id)
    ElMessage.success('已删除')
    if (activeConn.value?.id === conn.id) resetWorkspace()
    await loadConnections()
  } catch (e: any) {
    ElMessage.error(e?.message || '删除失败')
  }
}

// ---------- SQL 语法高亮 ----------

function escapeHtml(text: string): string {
  return text
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

function isWordStartChar(c: string): boolean {
  return /[A-Za-z_]/.test(c)
}

function isWordPartChar(c: string): boolean {
  return /[A-Za-z0-9_$]/.test(c)
}

function isBackslashEscape(dialect: DatabaseDialect): boolean {
  return dialect === 'mysql'
}

function highlightSQL(sql: string, dialect: DatabaseDialect): string {
  let out = ''
  const n = sql.length
  let i = 0
  const scanQuoted = (start: number, closer: string, allowBackslash: boolean): number => {
    let j = start + 1
    while (j < n) {
      if (allowBackslash && sql[j] === '\\') {
        j += 2
        continue
      }
      if (sql[j] === closer) {
        if (j + 1 < n && sql[j + 1] === closer) {
          j += 2
          continue
        }
        j++
        break
      }
      j++
    }
    return Math.min(j, n)
  }
  while (i < n) {
    const c = sql[i]

    const dashComment =
      c === '-' && sql[i + 1] === '-' && (dialect !== 'mysql' || i + 2 >= n || /\s/.test(sql[i + 2]))
    if (dashComment) {
      let j = i + 2
      while (j < n && sql[j] !== '\n') j++
      out += `<span class="sql-comment">${escapeHtml(sql.slice(i, j))}</span>`
      i = j
      continue
    }
    if (c === '#' && dialect === 'mysql') {
      let j = i + 1
      while (j < n && sql[j] !== '\n') j++
      out += `<span class="sql-comment">${escapeHtml(sql.slice(i, j))}</span>`
      i = j
      continue
    }
    if (c === '/' && sql[i + 1] === '*') {
      const end = sql.indexOf('*/', i + 2)
      const j = end === -1 ? n : end + 2
      out += `<span class="sql-comment">${escapeHtml(sql.slice(i, j))}</span>`
      i = j
      continue
    }
    if (c === "'") {
      const stop = scanQuoted(i, "'", isBackslashEscape(dialect))
      out += `<span class="sql-str">${escapeHtml(sql.slice(i, stop))}</span>`
      i = stop
      continue
    }
    if (c === '"') {
      // MySQL 默认双引号是字符串；Oracle / 达梦 / PostgreSQL / SQL Server 为标识符引用。
      const stop = scanQuoted(i, '"', isBackslashEscape(dialect))
      const cls = dialect === 'mysql' ? 'sql-str' : 'sql-ident'
      out += `<span class="${cls}">${escapeHtml(sql.slice(i, stop))}</span>`
      i = stop
      continue
    }
    if (c === '`') {
      const stop = scanQuoted(i, '`', false)
      out += `<span class="sql-ident">${escapeHtml(sql.slice(i, stop))}</span>`
      i = stop
      continue
    }
    if (c === '[' && dialect === 'sqlserver') {
      const stop = scanQuoted(i, ']', false)
      out += `<span class="sql-ident">${escapeHtml(sql.slice(i, stop))}</span>`
      i = stop
      continue
    }
    if (isWordStartChar(c)) {
      let j = i + 1
      while (j < n && isWordPartChar(sql[j])) j++
      const word = sql.slice(i, j)
      if (SQL_KEYWORD_SET.has(word.toUpperCase())) {
        out += `<span class="sql-kw">${escapeHtml(word)}</span>`
      } else {
        out += escapeHtml(word)
      }
      i = j
      continue
    }
    if (/[0-9]/.test(c)) {
      let j = i + 1
      while (j < n && /[0-9a-fA-FxX._]/.test(sql[j])) j++
      out += `<span class="sql-num">${escapeHtml(sql.slice(i, j))}</span>`
      i = j
      continue
    }
    out += escapeHtml(c)
    i++
  }
  // 保留结尾换行，避免 textarea 与高亮层高度不一致
  if (sql.endsWith('\n')) out += '\n'
  return out
}

// ---------- SQL 关键字 / 库表字段自动提示 ----------

function syncEditorScroll() {
  const ta = textareaRef.value
  const pre = highlightRef.value
  if (!ta || !pre) return
  pre.scrollTop = ta.scrollTop
  pre.scrollLeft = ta.scrollLeft
  if (suggestions.value.length) positionSuggestions()
}

function closeSuggestions() {
  suggestions.value = []
  suggestionIndex.value = 0
  suggestionRange.value = null
}

function isInsideStringOrComment(text: string, caret: number, dialect: DatabaseDialect): boolean {
  const allowBackslash = isBackslashEscape(dialect)
  let i = 0
  while (i < caret) {
    const c = text[i]
    if (c === "'" || c === '"' || c === '`' || (c === '[' && dialect === 'sqlserver')) {
      const closer = c === '[' ? ']' : c
      const backslash = allowBackslash && (c === "'" || (c === '"' && dialect === 'mysql'))
      i++
      let closed = false
      while (i < caret) {
        if (backslash && text[i] === '\\') {
          i += 2
          continue
        }
        if (text[i] === closer) {
          if (i + 1 < caret && text[i + 1] === closer) {
            i += 2
            continue
          }
          i++
          closed = true
          break
        }
        i++
      }
      if (!closed) return true
      continue
    }
    if (
      c === '-' &&
      text[i + 1] === '-' &&
      (dialect !== 'mysql' || i + 2 >= text.length || /\s/.test(text[i + 2]))
    ) {
      const nl = text.indexOf('\n', i)
      if (nl === -1 || nl >= caret) return true
      i = nl + 1
      continue
    }
    if (c === '#' && dialect === 'mysql') {
      const nl = text.indexOf('\n', i)
      if (nl === -1 || nl >= caret) return true
      i = nl + 1
      continue
    }
    if (c === '/' && text[i + 1] === '*') {
      const end = text.indexOf('*/', i + 2)
      if (end === -1 || end + 2 > caret) return true
      i = end + 2
      continue
    }
    i++
  }
  return false
}

function wordAtCaret(value: string, caret: number): { start: number; word: string } {
  let start = caret
  while (start > 0 && isWordPartChar(value[start - 1])) start--
  return { start, word: value.slice(start, caret) }
}

function getCaretCoords(ta: HTMLTextAreaElement, pos: number): { top: number; left: number; lineHeight: number } {
  const style = window.getComputedStyle(ta)
  const mirror = document.createElement('div')
  const props = [
    'fontFamily', 'fontSize', 'fontWeight', 'fontStyle', 'letterSpacing', 'lineHeight',
    'textTransform', 'paddingTop', 'paddingRight', 'paddingBottom', 'paddingLeft', 'tabSize',
  ] as const
  mirror.style.position = 'absolute'
  mirror.style.visibility = 'hidden'
  mirror.style.top = '0'
  mirror.style.left = '-9999px'
  mirror.style.border = '0'
  mirror.style.boxSizing = 'content-box'
  mirror.style.whiteSpace = 'pre-wrap'
  mirror.style.wordBreak = 'break-word'
  mirror.style.overflowWrap = 'break-word'
  for (const p of props) {
    ;(mirror.style as any)[p] = (style as any)[p]
  }
  const padLeft = parseFloat(style.paddingLeft) || 0
  const padRight = parseFloat(style.paddingRight) || 0
  mirror.style.width = `${Math.max(0, ta.clientWidth - padLeft - padRight)}px`
  mirror.textContent = ta.value.slice(0, pos)
  const marker = document.createElement('span')
  marker.textContent = ta.value.slice(pos) || '.'
  mirror.appendChild(marker)
  document.body.appendChild(mirror)
  const lineHeight = parseFloat(style.lineHeight) || (parseFloat(style.fontSize) || 13) * 1.5
  const top = marker.offsetTop - ta.scrollTop
  const left = marker.offsetLeft - ta.scrollLeft
  document.body.removeChild(mirror)
  return { top, left, lineHeight }
}

function positionSuggestions() {
  const ta = textareaRef.value
  if (!ta) return
  const caret = suggestionRange.value?.end ?? ta.selectionStart ?? ta.value.length
  const coords = getCaretCoords(ta, caret)
  const shellWidth = editorShellRef.value?.clientWidth || 600
  const popupWidth = 250
  suggestionPos.value = {
    top: coords.top + coords.lineHeight + 4,
    left: Math.max(0, Math.min(coords.left, shellWidth - popupWidth)),
  }
}

function columnCacheKey(schema: string, table: string): string {
  return `${schema}\u0000${table}`
}

function unquoteIdent(raw: string): string {
  const s = raw.trim()
  if (s.length >= 2) {
    if (s.startsWith('`') && s.endsWith('`')) return s.slice(1, -1).replace(/``/g, '`')
    if (s.startsWith('"') && s.endsWith('"')) return s.slice(1, -1).replace(/""/g, '"')
    if (s.startsWith('[') && s.endsWith(']')) return s.slice(1, -1).replace(/]]/g, ']')
  }
  return s
}

function identFromMatch(m: RegExpMatchArray, backtickGroup: number, plainGroup: number): string {
  if (m[backtickGroup] !== undefined) return m[backtickGroup].replace(/``/g, '`')
  return m[plainGroup] || ''
}

function splitQualifiedName(raw: string): { schema: string; table: string } | null {
  const s = raw.trim()
  const parts: string[] = []
  let i = 0
  while (i < s.length) {
    while (i < s.length && /\s/.test(s[i])) i++
    const ch = s[i]
    if (ch === '`' || ch === '"' || ch === '[') {
      const closer = ch === '[' ? ']' : ch
      let j = i + 1
      let buf = ''
      while (j < s.length) {
        if (s[j] === closer) {
          if (j + 1 < s.length && s[j + 1] === closer) {
            buf += closer
            j += 2
            continue
          }
          j++
          break
        }
        buf += s[j]
        j++
      }
      parts.push(buf)
      i = j
    } else {
      let j = i
      while (j < s.length && /[A-Za-z0-9_$]/.test(s[j])) j++
      if (j === i) {
        i++
        continue
      }
      parts.push(s.slice(i, j))
      i = j
    }
    while (i < s.length && /\s/.test(s[i])) i++
    if (s[i] === '.') i++
  }
  if (!parts.length) return null
  if (parts.length === 1) return { schema: '', table: parts[0] }
  return { schema: parts[parts.length - 2], table: parts[parts.length - 1] }
}

const NON_ALIAS_WORDS = new Set([
  'where', 'on', 'using', 'join', 'inner', 'left', 'right', 'full', 'outer', 'cross',
  'set', 'values', 'value', 'limit', 'order', 'group', 'having', 'union', 'for', 'lock',
  'as', 'and', 'or', 'select', 'from', 'into', 'update', 'delete', 'insert', 'table',
  'straight_join', 'natural', 'returning',
])

// parseTableRefs 从当前 SQL 中提取 FROM / JOIN / UPDATE / INTO 后的表引用与别名。
function parseTableRefs(sql: string): TableRef[] {
  const refs: TableRef[] = []
  const re = /\b(?:from|join|update|into)\s+((?:`(?:[^`]|``)+`|[A-Za-z0-9_$]+)(?:\s*\.\s*(?:`(?:[^`]|``)+`|[A-Za-z0-9_$]+))?)(?:\s+(?:as\s+)?(?!(?:where|on|using|join|inner|left|right|full|outer|cross|set|values|limit|order|group|having|union|for|lock|and|or|select|from|into|update|delete|insert|table|straight_join|natural|returning)\b)(`(?:[^`]|``)+`|[A-Za-z0-9_$]+))?/gi
  let m: RegExpExecArray | null
  while ((m = re.exec(sql)) !== null) {
    const parts = splitQualifiedName(m[1])
    if (!parts) continue
    let alias = ''
    if (m[2]) {
      const candidate = unquoteIdent(m[2])
      if (!NON_ALIAS_WORDS.has(candidate.toLowerCase())) alias = candidate
    }
    refs.push({ schema: parts.schema, table: parts.table, alias })
  }
  return refs
}

function canonicalSchemaName(name: string): string {
  if (!name) return ''
  const lower = name.toLowerCase()
  return schemas.value.find((s) => s.toLowerCase() === lower) || name
}

function canonicalTableName(schema: string, table: string): string {
  const lower = table.toLowerCase()
  const targetSchema = schema || activeSchema.value
  if (targetSchema === activeSchema.value) {
    const hit = tables.value.find((t) => t.toLowerCase() === lower)
    if (hit) return hit
  }
  return table
}

// resolveDotContext 解析点号前标识符：库名 -> 表列表；表名/别名 -> 字段列表。
function resolveDotContext(value: string, dotIndex: number): DotContext | null {
  const beforeDot = value.slice(0, dotIndex)
  const m = beforeDot.match(/(?:`((?:[^`]|``)+)`|([A-Za-z0-9_$]+))\s*$/)
  if (!m) return null
  const ident = identFromMatch(m, 1, 2)
  const identStart = dotIndex - m[0].length
  const beforeIdent = value.slice(0, identStart)
  const m2 = beforeIdent.match(/(?:`((?:[^`]|``)+)`|([A-Za-z0-9_$]+))\s*\.\s*$/)
  if (m2) {
    const schemaRaw = identFromMatch(m2, 1, 2)
    const schema = canonicalSchemaName(schemaRaw)
    return { type: 'columns', schema, table: canonicalTableName(schema, ident) }
  }
  const lower = ident.toLowerCase()
  const refs = parseTableRefs(value)
  const byAlias = refs.find((r) => r.alias && r.alias.toLowerCase() === lower)
  if (byAlias) {
    const schema = canonicalSchemaName(byAlias.schema || activeSchema.value)
    return { type: 'columns', schema, table: canonicalTableName(schema, byAlias.table) }
  }
  const byTable = refs.find((r) => r.table.toLowerCase() === lower)
  if (byTable) {
    const schema = canonicalSchemaName(byTable.schema || activeSchema.value)
    return { type: 'columns', schema, table: canonicalTableName(schema, byTable.table) }
  }
  const tableHit = tables.value.find((t) => t.toLowerCase() === lower)
  if (tableHit) {
    const schema = canonicalSchemaName(activeSchema.value)
    return { type: 'columns', schema, table: tableHit }
  }
  const schemaHit = schemas.value.find((s) => s.toLowerCase() === lower)
  if (schemaHit) return { type: 'tables', schema: schemaHit }
  return null
}

function detectClauseContext(value: string, wordStart: number): 'table' | 'column' | 'general' {
  const before = value.slice(0, wordStart).replace(/[;\s]+$/, '')
  const m = before.match(/([A-Za-z_]+)$/)
  if (!m) return 'general'
  const kw = m[1].toUpperCase()
  if (['FROM', 'JOIN', 'UPDATE', 'INTO', 'TABLE'].includes(kw)) return 'table'
  if (['SELECT', 'WHERE', 'AND', 'OR', 'ON', 'SET', 'BY', 'HAVING', 'USING'].includes(kw)) return 'column'
  return 'general'
}

function kindLabel(kind: SuggestionKind): string {
  switch (kind) {
    case 'keyword':
      return '关键字'
    case 'table':
      return '表'
    case 'column':
      return '字段'
    case 'schema':
      return '库'
  }
}

function insertTextForSuggestion(item: SqlSuggestion): string {
  if (item.kind === 'keyword') return item.label
  const simple = /^[A-Za-z_][A-Za-z0-9_$]*$/.test(item.label) && !SQL_KEYWORD_SET.has(item.label.toUpperCase())
  return simple ? item.label : quoteSqlIdent(item.label)
}

async function ensureTableColumns(schema: string, table: string) {
  const conn = activeConn.value
  const schemaName = canonicalSchemaName(schema || activeSchema.value)
  const tableName = canonicalTableName(schemaName, table)
  if (!conn || !schemaName || !tableName) return
  const key = columnCacheKey(schemaName, tableName)
  if (tableColumnsCache[key] || loadingColumnKeys.has(key)) return
  const connId = conn.id
  loadingColumnKeys.add(key)
  try {
    const cols = await databaseApi.columns(connId, schemaName, tableName)
    if (activeConn.value?.id !== connId) return
    tableColumnsCache[key] = cols || []
  } catch {
    if (activeConn.value?.id === connId) tableColumnsCache[key] = []
  } finally {
    loadingColumnKeys.delete(key)
    if (activeConn.value?.id === connId) refreshSuggestionsIfFocused()
  }
}

async function ensureSchemaTables(schema: string) {
  const conn = activeConn.value
  const schemaName = canonicalSchemaName(schema)
  if (!conn || !schemaName) return
  if (schemaTablesCache[schemaName] || loadingSchemaKeys.has(schemaName)) return
  if (schemaName === activeSchema.value) {
    if (loadingTables.value) return
    schemaTablesCache[schemaName] = [...tables.value]
    return
  }
  const connId = conn.id
  loadingSchemaKeys.add(schemaName)
  try {
    const list = await databaseApi.tables(connId, schemaName)
    if (activeConn.value?.id !== connId) return
    schemaTablesCache[schemaName] = list || []
  } catch {
    if (activeConn.value?.id === connId) schemaTablesCache[schemaName] = []
  } finally {
    loadingSchemaKeys.delete(schemaName)
    if (activeConn.value?.id === connId) refreshSuggestionsIfFocused()
  }
}

function prefetchReferencedTables(value: string) {
  for (const ref of parseTableRefs(value)) {
    const schema = canonicalSchemaName(ref.schema || activeSchema.value)
    const lower = ref.table.toLowerCase()
    const known =
      schema === activeSchema.value
        ? tables.value.find((t) => t.toLowerCase() === lower)
        : (schemaTablesCache[schema] || []).find((t) => t.toLowerCase() === lower)
    if (known) void ensureTableColumns(schema, known)
  }
}

function refreshSuggestionsIfFocused() {
  const ta = textareaRef.value
  if (!ta || document.activeElement !== ta) return
  updateSuggestions(false)
}

function buildSuggestions(
  dotCtx: DotContext | null,
  prefix: string,
  clauseCtx: 'table' | 'column' | 'general',
): SqlSuggestion[] {
  const lower = prefix.toLowerCase()
  const matches = (text: string) => text.toLowerCase().startsWith(lower)

  if (dotCtx) {
    if (dotCtx.type === 'tables') {
      const list = schemaTablesCache[dotCtx.schema] || []
      return list
        .filter(matches)
        .slice(0, SUGGESTION_LIMIT)
        .map((t) => ({ label: t, kind: 'table' as const, detail: dotCtx.schema }))
    }
    const cols = tableColumnsCache[columnCacheKey(dotCtx.schema, dotCtx.table)] || []
    return cols
      .filter((c) => matches(c.name))
      .slice(0, SUGGESTION_LIMIT)
      .map((c) => ({ label: c.name, kind: 'column' as const, detail: c.dataType || '' }))
  }

  const refs = parseTableRefs(sqlText.value)
  const columns: SqlSuggestion[] = []
  const seenCols = new Set<string>()
  for (const ref of refs) {
    const schema = canonicalSchemaName(ref.schema || activeSchema.value)
    const table = canonicalTableName(schema, ref.table)
    const cols = tableColumnsCache[columnCacheKey(schema, table)] || []
    for (const c of cols) {
      if (!matches(c.name)) continue
      const key = c.name.toLowerCase()
      if (seenCols.has(key)) continue
      seenCols.add(key)
      columns.push({ label: c.name, kind: 'column', detail: c.dataType || table })
    }
  }
  const tableItems: SqlSuggestion[] = tables.value
    .filter(matches)
    .map((t) => ({ label: t, kind: 'table', detail: activeSchema.value }))
  const schemaItems: SqlSuggestion[] = schemas.value
    .filter(matches)
    .map((s) => ({ label: s, kind: 'schema', detail: '数据库' }))
  const keywordItems: SqlSuggestion[] = SQL_KEYWORDS.filter((k) => k.startsWith(prefix.toUpperCase())).map(
    (k) => ({ label: k, kind: 'keyword' }),
  )

  let ordered: SqlSuggestion[]
  if (clauseCtx === 'table') ordered = [...tableItems, ...schemaItems, ...columns, ...keywordItems]
  else if (clauseCtx === 'column') ordered = [...columns, ...keywordItems, ...tableItems, ...schemaItems]
  else ordered = [...keywordItems, ...columns, ...tableItems, ...schemaItems]

  const seen = new Set<string>()
  const out: SqlSuggestion[] = []
  for (const item of ordered) {
    const key = `${item.kind}:${item.label.toLowerCase()}`
    if (seen.has(key)) continue
    seen.add(key)
    out.push(item)
    if (out.length >= SUGGESTION_LIMIT) break
  }
  return out
}

function updateSuggestions(force = false) {
  const ta = textareaRef.value
  if (!ta) return
  const value = sqlText.value
  const caret = ta.selectionStart ?? value.length
  if (isInsideStringOrComment(value, caret, activeDialect())) {
    closeSuggestions()
    return
  }
  const { start, word } = wordAtCaret(value, caret)
  let p = start - 1
  while (p >= 0 && /\s/.test(value[p])) p--
  let dotCtx: DotContext | null = null
  if (p >= 0 && value[p] === '.') {
    dotCtx = resolveDotContext(value, p)
    if (!dotCtx) {
      closeSuggestions()
      return
    }
  }
  const clauseCtx = dotCtx ? 'general' : detectClauseContext(value, start)
  if (!dotCtx) prefetchReferencedTables(value)
  if (dotCtx?.type === 'tables') {
    void ensureSchemaTables(dotCtx.schema)
  } else if (dotCtx?.type === 'columns') {
    void ensureTableColumns(dotCtx.schema, dotCtx.table)
  }
  if (!word && !force && !dotCtx && clauseCtx !== 'table' && clauseCtx !== 'column') {
    closeSuggestions()
    return
  }
  const items = buildSuggestions(dotCtx, word, clauseCtx)
  if (
    !dotCtx &&
    !force &&
    word &&
    items.length === 1 &&
    items[0].kind === 'keyword' &&
    items[0].label.toUpperCase() === word.toUpperCase()
  ) {
    closeSuggestions()
    return
  }
  suggestionRange.value = { start, end: caret }
  if (!items.length) {
    suggestions.value = []
    suggestionIndex.value = 0
    return
  }
  suggestions.value = items
  suggestionIndex.value = 0
  nextTick(positionSuggestions)
}

function acceptSuggestion(item: SqlSuggestion) {
  const range = suggestionRange.value
  const ta = textareaRef.value
  if (!range || !ta) return
  const value = sqlText.value
  const before = value.slice(0, range.start)
  const after = value.slice(range.end)
  const needSpace = after.length === 0 || !/^[\s;,).]/.test(after)
  const insert = insertTextForSuggestion(item) + (needSpace ? ' ' : '')
  sqlText.value = before + insert + after
  closeSuggestions()
  nextTick(() => {
    const pos = before.length + insert.length
    ta.focus()
    ta.setSelectionRange(pos, pos)
    syncEditorScroll()
  })
}

function onEditorInput(e: Event) {
  const ta = e.target as HTMLTextAreaElement
  sqlText.value = ta.value
  syncEditorScroll()
  updateSuggestions(false)
}

function onEditorClick() {
  updateSuggestions(false)
}

function onEditorKeydown(e: KeyboardEvent) {
  if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
    e.preventDefault()
    closeSuggestions()
    if (e.shiftKey) executeCurrentStatement()
    else executeQuery()
    return
  }
  if (suggestions.value.length) {
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      suggestionIndex.value = (suggestionIndex.value + 1) % suggestions.value.length
      return
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault()
      suggestionIndex.value = (suggestionIndex.value - 1 + suggestions.value.length) % suggestions.value.length
      return
    }
    if (e.key === 'Enter' || e.key === 'Tab') {
      e.preventDefault()
      const item = suggestions.value[suggestionIndex.value]
      if (item) acceptSuggestion(item)
      return
    }
    if (e.key === 'Escape') {
      e.preventDefault()
      closeSuggestions()
      return
    }
  }
  if ((e.ctrlKey || e.metaKey) && e.code === 'Space') {
    e.preventDefault()
    updateSuggestions(true)
  }
}

function setEditorText(text: string) {
  sqlText.value = text
  closeSuggestions()
  nextTick(() => {
    const ta = textareaRef.value
    if (ta) {
      ta.scrollTop = 0
      ta.scrollLeft = 0
    }
    syncEditorScroll()
  })
}

function clearEditor() {
  setEditorText('')
}

// ---------- SQL 执行（执行全部 / 当前语句 / 选中；顺序或并行） ----------

interface SqlSegment {
  start: number
  end: number
  sql: string
}

// splitSqlSegments 按分号拆分语句并保留原文位置，忽略字符串/标识符/注释中的分号（按当前数据库方言解析引号）。
function splitSqlSegments(text: string, dialect: DatabaseDialect): SqlSegment[] {
  const segs: SqlSegment[] = []
  const n = text.length
  const allowBackslash = isBackslashEscape(dialect)
  let i = 0
  let segStart = 0
  let hasContent = false

  const flush = (end: number) => {
    if (hasContent) {
      const raw = text.slice(segStart, end)
      const trimmed = raw.trim()
      if (trimmed) {
        const leading = raw.length - raw.trimStart().length
        const startPos = segStart + leading
        segs.push({ start: startPos, end: startPos + trimmed.length, sql: trimmed })
      }
    }
    segStart = end + 1
    hasContent = false
  }

  while (i < n) {
    const c = text[i]
    if (c === "'" || c === '"' || c === '`' || (c === '[' && dialect === 'sqlserver')) {
      const closer = c === '[' ? ']' : c
      const backslash = allowBackslash && (c === "'" || (c === '"' && dialect === 'mysql'))
      i++
      while (i < n) {
        if (backslash && text[i] === '\\') {
          i += 2
          continue
        }
        if (text[i] === closer) {
          if (i + 1 < n && text[i + 1] === closer) {
            i += 2
            continue
          }
          i++
          break
        }
        i++
      }
      hasContent = true
      continue
    }
    if (
      c === '-' &&
      text[i + 1] === '-' &&
      (dialect !== 'mysql' || i + 2 >= n || /\s/.test(text[i + 2]))
    ) {
      const nl = text.indexOf('\n', i)
      i = nl === -1 ? n : nl
      continue
    }
    if (c === '#' && dialect === 'mysql') {
      const nl = text.indexOf('\n', i)
      i = nl === -1 ? n : nl
      continue
    }
    if (c === '/' && text[i + 1] === '*') {
      const endComment = text.indexOf('*/', i + 2)
      i = endComment === -1 ? n : endComment + 2
      continue
    }
    if (c === ';') {
      flush(i)
      i++
      continue
    }
    if (!/\s/.test(c)) hasContent = true
    i++
  }
  flush(n)
  return segs
}

function currentStatementText(): string | null {
  const text = sqlText.value
  const ta = textareaRef.value
  const caret = ta ? (ta.selectionStart ?? text.length) : text.length
  const segs = splitSqlSegments(text, activeDialect())
  if (!segs.length) return null
  const hit = segs.find((seg) => caret >= seg.start && caret <= seg.end)
  if (hit) return hit.sql
  const prev = [...segs].reverse().find((seg) => seg.end < caret)
  return prev ? prev.sql : segs[0].sql
}

function executeSelection() {
  const ta = textareaRef.value
  if (!ta) return
  const selected = sqlText.value.slice(ta.selectionStart ?? 0, ta.selectionEnd ?? 0)
  if (!selected.trim()) {
    ElMessage.warning('请先在编辑器中选中要执行的 SQL')
    return
  }
  closeSuggestions()
  executeSqlText(selected)
}

function executeCurrentStatement() {
  const stmt = currentStatementText()
  if (!stmt) {
    ElMessage.warning('当前位置没有可执行的 SQL 语句')
    return
  }
  closeSuggestions()
  executeSqlText(stmt)
}

function stopExecution() {
  if (activeAbort) {
    activeAbort.abort()
    activeAbort = null
  }
}

async function executeSqlText(rawSql: string) {
  const conn = activeConn.value
  if (!conn) {
    ElMessage.warning('请先选择数据库连接')
    return
  }
  const sql = rawSql.trim()
  if (!sql) {
    ElMessage.warning('请输入 SQL 语句')
    return
  }
  executing.value = true
  errorMsg.value = ''
  closeSuggestions()
  const controller = new AbortController()
  activeAbort = controller
  try {
    const batch = await databaseApi.queryBatch(
      conn.id,
      {
        database: activeSchema.value || undefined,
        sql,
        limit: limit.value,
        mode: execMode.value,
      },
      { signal: controller.signal },
    )
    if (activeConn.value?.id !== conn.id) return
    batchResult.value = batch
    slots.value = batch.statements.map((outcome) => ({
      outcome,
      gridRows:
        outcome.status === 'success' && outcome.result && outcome.result.statementType === 'query'
          ? buildGridRows(outcome.result)
          : [],
      sort: null,
      filterText: '',
      page: 1,
    }))
    for (const outcome of batch.statements) {
      const res = outcome.result
      if (outcome.status === 'success' && res && res.table && res.database) {
        tableColumnsCache[columnCacheKey(res.database, res.table)] = res.columns
      }
    }
    activeSlotIndex.value = 0
    editing.value = null
    selection.value = null
    scrollGridToTop()
  } catch (e: any) {
    if (e?.canceled || e?.code === 'ERR_CANCELED') {
      ElMessage.info('已停止执行')
      return
    }
    if (activeConn.value?.id !== conn.id) return
    clearResults()
    errorMsg.value = e?.message || 'SQL 执行失败'
  } finally {
    if (activeAbort === controller) activeAbort = null
    executing.value = false
  }
}

async function executeQuery() {
  await executeSqlText(sqlText.value)
}

function switchSlot(idx: number) {
  if (idx === activeSlotIndex.value) return
  commitEdit()
  selection.value = null
  activeSlotIndex.value = idx
}

function slotSummary(outcome: DatabaseStatementOutcome): string {
  const res = outcome.result
  if (outcome.status === 'error' || !res) return `耗时 ${outcome.elapsedMs} ms`
  if (res.statementType === 'query') return `共 ${res.rowCount} 行 · 耗时 ${res.elapsedMs} ms`
  return `执行成功，影响 ${res.affectedRows} 行 · 耗时 ${res.elapsedMs} ms`
}

function sqlSnippet(sql: string, max = 40): string {
  const flat = sql.replace(/\s+/g, ' ').trim()
  return flat.length > max ? `${flat.slice(0, max)}…` : flat
}

// ---------- 结果网格与编辑 ----------

function buildGridRows(res: DatabaseQueryResult): GridRow[] {
  return res.rows.map((raw) => {
    const cells = raw.map((v) => (v === null || v === undefined ? null : String(v)))
    return {
      key: ++rowKeySeq,
      cells: [...cells],
      originCells: [...cells],
      rawOrigin: raw,
      isNew: false,
      deleted: false,
    }
  })
}

function isRowDirty(row: GridRow): boolean {
  if (row.deleted) return false
  if (row.isNew) return row.cells.some((c) => c !== null)
  if (!row.originCells) return false
  return row.cells.some((c, i) => c !== row.originCells![i])
}

function isEditing(row: GridRow, colIndex: number): boolean {
  const cur = editing.value
  return (
    !!cur &&
    cur.slotIndex === activeSlotIndex.value &&
    cur.rowKey === row.key &&
    cur.colIndex === colIndex
  )
}

function startEdit(row: GridRow, colIndex: number, col: DatabaseColumn) {
  if (!activeResult.value?.editable || row.deleted || col.readOnly) return
  editing.value = { slotIndex: activeSlotIndex.value, rowKey: row.key, colIndex }
  editValue.value = row.cells[colIndex] ?? ''
}

function setEditInput(el: any) {
  if (!el) return
  nextTick(() => {
    el.focus?.()
    el.select?.()
  })
}

function commitEdit() {
  const cur = editing.value
  if (!cur) return
  editing.value = null
  const slot = slots.value[cur.slotIndex]
  const row = slot?.gridRows.find((r) => r.key === cur.rowKey)
  const col = slot?.outcome.result?.columns[cur.colIndex]
  if (!row || !col || col.readOnly) return
  const value = editValue.value
  if (row.isNew) {
    row.cells[cur.colIndex] = value === '' ? null : value
  } else {
    const original = row.originCells ? row.originCells[cur.colIndex] : null
    row.cells[cur.colIndex] = value === '' && original === null ? null : value
  }
}

function cancelEdit() {
  editing.value = null
}

function createNewGridRow(colCount: number): GridRow {
  return {
    key: ++rowKeySeq,
    cells: Array.from({ length: colCount }, () => null),
    originCells: null,
    rawOrigin: null,
    isNew: true,
    deleted: false,
  }
}

function addNewRow() {
  const slot = activeSlot.value
  const res = activeResult.value
  if (!slot || !res?.editable) return
  slot.gridRows.push(createNewGridRow(res.columns.length))
  slot.page = Math.max(1, Math.ceil(activeProcessedRows.value.length / pageSize.value))
}

function removeNewRow(row: GridRow) {
  const slot = activeSlot.value
  if (!slot) return
  const idx = slot.gridRows.findIndex((r) => r.key === row.key)
  if (idx >= 0) slot.gridRows.splice(idx, 1)
  if (editing.value?.rowKey === row.key) editing.value = null
}

function toggleDelete(row: GridRow) {
  if (row.isNew) return
  row.deleted = !row.deleted
  if (row.deleted && editing.value?.rowKey === row.key) editing.value = null
}

function rowClassName({ row }: { row: GridRow }): string {
  const classes: string[] = []
  if (row.isNew) classes.push('row-new')
  if (row.deleted) classes.push('row-deleted')
  return classes.join(' ')
}

function cellClassName({ row, column }: { row: GridRow; column: any }): string {
  const key = column?.columnKey
  if (typeof key !== 'string' || !key.startsWith('col-')) return ''
  const idx = Number(key.slice(4))
  if (Number.isNaN(idx)) return ''
  const classes: string[] = []
  if (!row.deleted && !row.isNew && row.originCells && row.cells[idx] !== row.originCells[idx]) {
    classes.push('cell-dirty')
  }
  if (selectedCells.value.has(`${row.key}:${idx}`)) classes.push('cell-selected')
  return classes.join(' ')
}

function cellTitle(row: GridRow, idx: number): string {
  const v = row.cells[idx]
  return v === null ? 'NULL' : v
}

function toggleSort(colIndex: number) {
  const slot = activeSlot.value
  if (!slot) return
  if (!slot.sort || slot.sort.colIndex !== colIndex) slot.sort = { colIndex, order: 'asc' }
  else if (slot.sort.order === 'asc') slot.sort = { colIndex, order: 'desc' }
  else slot.sort = null
  slot.page = 1
  selection.value = null
  scrollGridToTop()
}

function sortIndicator(colIndex: number): string {
  const sort = activeSlot.value?.sort
  if (!sort || sort.colIndex !== colIndex) return ''
  return sort.order === 'asc' ? '▲' : '▼'
}

function selectCell(row: GridRow, colIndex: number, e: MouseEvent) {
  if (!activeSlot.value) return
  if (e.shiftKey && selection.value && selection.value.slotIndex === activeSlotIndex.value) {
    selection.value = { ...selection.value, focusRowKey: row.key, focusCol: colIndex }
  } else {
    selection.value = {
      slotIndex: activeSlotIndex.value,
      anchorRowKey: row.key,
      focusRowKey: row.key,
      anchorCol: colIndex,
      focusCol: colIndex,
    }
  }
  nextTick(() => gridWrapRef.value?.focus({ preventScroll: true }))
}

function clearSelection() {
  selection.value = null
}

function onCellDblClick(row: GridRow, colIndex: number, col: DatabaseColumn) {
  if (activeResult.value?.editable && !col.readOnly && !row.deleted) startEdit(row, colIndex, col)
  else openCellViewer(row, colIndex, col)
}

function openCellViewer(row: GridRow, colIndex: number, col: DatabaseColumn) {
  const v = row.cells[colIndex]
  let text = v === null ? 'NULL' : v
  let pretty = false
  if (v !== null) {
    const trimmed = v.trim()
    if (
      (trimmed.startsWith('{') && trimmed.endsWith('}')) ||
      (trimmed.startsWith('[') && trimmed.endsWith(']'))
    ) {
      try {
        text = JSON.stringify(JSON.parse(v), null, 2)
        pretty = true
      } catch {
        /* 非 JSON 保持原文 */
      }
    }
  }
  cellViewer.title = `${col.name}${col.dataType ? ' · ' + col.dataType : ''}`
  cellViewer.value = text
  cellViewer.pretty = pretty
  cellViewer.visible = true
}

function openSelectedCellViewer() {
  const res = activeResult.value
  const sel = selection.value
  if (!res || !sel || sel.slotIndex !== activeSlotIndex.value) {
    ElMessage.warning('请先选中一个单元格')
    return
  }
  const row = activeProcessedRows.value.find((r) => r.key === sel.anchorRowKey)
  const col = res.columns[sel.anchorCol]
  if (!row || !col) return
  openCellViewer(row, sel.anchorCol, col)
}

async function copyCellViewer() {
  if (await copyText(cellViewer.value)) ElMessage.success('已复制单元格内容')
  else ElMessage.error('复制失败，请手动复制')
}

function buildSelectionTSV(): string | null {
  const bounds = getSelectionBounds()
  const res = activeResult.value
  if (!bounds || !res) return null
  const maxCol = Math.min(bounds.cEnd, res.columns.length - 1)
  if (maxCol < bounds.cStart) return null
  const lines: string[] = []
  for (const row of bounds.rows) {
    const cells: string[] = []
    for (let c = bounds.cStart; c <= maxCol; c++) {
      const v = row.cells[c]
      cells.push(v === null ? '' : v.replace(/\t/g, ' ').replace(/\r?\n/g, ' '))
    }
    lines.push(cells.join('\t'))
  }
  return lines.join('\n')
}

async function copySelection() {
  const text = buildSelectionTSV()
  if (text === null) {
    ElMessage.warning('请先选中要复制的单元格')
    return
  }
  if (await copyText(text)) ElMessage.success('已复制选中单元格')
  else ElMessage.error('复制失败，请手动复制')
}

function onGridKeydown(e: KeyboardEvent) {
  if (editing.value) return
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'c') {
    if (selection.value) {
      e.preventDefault()
      void copySelection()
    }
  }
}

function onGridPaste(e: ClipboardEvent) {
  if (editing.value) return
  if (!activeResult.value?.editable) return
  if (!selection.value) return
  const text = e.clipboardData?.getData('text/plain') ?? ''
  if (text === '') return
  e.preventDefault()
  applyPasteText(text)
}

async function pasteFromClipboard() {
  if (!activeResult.value?.editable) {
    ElMessage.warning('当前结果不可编辑，无法粘贴')
    return
  }
  if (!selection.value) {
    ElMessage.warning('请先选中目标单元格')
    return
  }
  if (!navigator.clipboard || !navigator.clipboard.readText) {
    ElMessage.warning('当前环境不支持读取剪贴板，请聚焦表格后使用 Ctrl/⌘+V')
    return
  }
  try {
    const text = await navigator.clipboard.readText()
    if (!text) {
      ElMessage.info('剪贴板为空')
      return
    }
    applyPasteText(text)
  } catch {
    ElMessage.warning('读取剪贴板失败，请聚焦表格后使用 Ctrl/⌘+V')
  }
}

function applyPasteText(text: string) {
  const slot = activeSlot.value
  const res = activeResult.value
  const sel = selection.value
  if (!slot || !res?.editable || !sel || sel.slotIndex !== activeSlotIndex.value) {
    ElMessage.warning('请先选中可编辑的目标单元格')
    return
  }
  const bounds = getSelectionBounds()
  if (!bounds) return
  const startCol = bounds.cStart
  const startRowIndex = bounds.startRowIndex
  const rows = activeProcessedRows.value.slice()
  const lines = text.replace(/\r\n/g, '\n').replace(/\r/g, '\n').replace(/\n$/, '').split('\n')
  const matrix = lines.map((line) => line.split('\t'))
  let changed = 0
  for (let r = 0; r < matrix.length; r++) {
    let targetRow = rows[startRowIndex + r]
    if (!targetRow) {
      targetRow = createNewGridRow(res.columns.length)
      slot.gridRows.push(targetRow)
      rows.push(targetRow)
    }
    for (let c = 0; c < matrix[r].length; c++) {
      const colIndex = startCol + c
      const col = res.columns[colIndex]
      if (!col || col.readOnly) continue
      const raw = matrix[r][c]
      const originalIsNull = !targetRow.isNew && targetRow.originCells?.[colIndex] === null
      const value = raw === '' ? (targetRow.isNew || originalIsNull ? null : '') : raw
      if (targetRow.cells[colIndex] !== value) {
        targetRow.cells[colIndex] = value
        changed++
      }
    }
  }
  if (changed > 0) {
    slot.page = Math.max(1, Math.ceil(activeProcessedRows.value.length / pageSize.value))
    ElMessage.success(`已粘贴 ${changed} 个单元格`)
  } else {
    ElMessage.info('没有可粘贴的更改')
  }
}

function csvEscape(value: string): string {
  if (/[",\r\n]/.test(value)) return `"${value.replace(/"/g, '""')}"`
  return value
}

function exportCSV() {
  const res = activeResult.value
  if (!res || res.statementType !== 'query' || !res.columns.length) return
  const rows = activeProcessedRows.value.filter((row) => !row.deleted)
  const header = res.columns.map((c) => csvEscape(c.name)).join(',')
  const lines = rows.map((row) => res.columns.map((_, i) => csvEscape(row.cells[i] ?? '')).join(','))
  const csv = '\uFEFF' + [header, ...lines].join('\r\n')
  const blob = new Blob([csv], { type: 'text/csv;charset=utf-8;' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  const now = new Date()
  const pad = (n: number) => String(n).padStart(2, '0')
  a.href = url
  a.download = `query-result-${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}${pad(now.getSeconds())}.csv`
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
  URL.revokeObjectURL(url)
  ElMessage.success(`已导出 ${rows.length} 行 CSV`)
}

function onPageSizeChange() {
  const slot = activeSlot.value
  if (slot) slot.page = 1
  selection.value = null
}

function buildChangesPayload(): DatabaseChanges | null {
  const slot = activeSlot.value
  const res = slot?.outcome.result
  if (!slot || !res || !res.editable || !res.table || !activeConn.value) return null
  const columns = res.columns
  const pkIndexes = (res.primaryKeys || []).map((pk) => ({
    name: pk,
    index: columns.findIndex((c) => c.name.toLowerCase() === pk.toLowerCase()),
  }))
  if (!pkIndexes.length || pkIndexes.some((p) => p.index < 0)) return null

  const updates: DatabaseChanges['updates'] = []
  const inserts: DatabaseChanges['inserts'] = []
  const deletes: DatabaseChanges['deletes'] = []

  for (const row of slot.gridRows) {
    if (row.isNew) {
      if (row.deleted) continue
      const entry: Record<string, unknown> = {}
      columns.forEach((col, i) => {
        const v = row.cells[i]
        if (v !== null && v !== undefined && !col.readOnly) entry[col.name] = v
      })
      if (Object.keys(entry).length) inserts.push(entry)
      continue
    }
    const keys: Record<string, unknown> = {}
    pkIndexes.forEach(({ name, index }) => {
      keys[name] = row.rawOrigin ? row.rawOrigin[index] : null
    })
    if (row.deleted) {
      deletes.push({ keys })
      continue
    }
    if (!isRowDirty(row)) continue
    const changes: Record<string, unknown> = {}
    columns.forEach((col, i) => {
      if (col.readOnly) return
      const cur = row.cells[i]
      const orig = row.originCells ? row.originCells[i] : null
      if (cur !== orig) changes[col.name] = cur
    })
    if (Object.keys(changes).length) updates.push({ keys, changes })
  }

  return {
    database: res.database || activeSchema.value,
    table: res.table,
    updates,
    inserts,
    deletes,
  }
}

function hasAnyOperation(changes: DatabaseChanges | null): changes is DatabaseChanges {
  return !!changes && (changes.updates.length > 0 || changes.inserts.length > 0 || changes.deletes.length > 0)
}

async function saveChanges() {
  const conn = activeConn.value
  if (!conn || !activeResult.value?.editable) return
  const changes = buildChangesPayload()
  if (!hasAnyOperation(changes)) {
    ElMessage.warning('没有需要保存的更改')
    return
  }
  saving.value = true
  try {
    const applied = await databaseApi.applyChanges(conn.id, changes)
    ElMessage.success(
      `已保存：更新 ${applied.updated} 行，新增 ${applied.inserted} 行，删除 ${applied.deleted} 行`,
    )
    if (activeConn.value?.id === conn.id) await executeQuery()
  } catch (e: any) {
    // 保存失败保留编辑现场，便于修正后重试
    ElMessage.error(e?.message || '保存失败')
  } finally {
    saving.value = false
  }
}

function resetChanges() {
  if (!sqlText.value.trim()) {
    ElMessage.warning('当前没有可重新执行的 SQL')
    return
  }
  executeQuery()
}

// ---------- 复制 SQL ----------

async function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      /* HTTP 或权限受限时降级 execCommand */
    }
  }
  try {
    const ta = document.createElement('textarea')
    ta.value = text
    ta.style.position = 'fixed'
    ta.style.top = '-1000px'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    const okCopy = document.execCommand('copy')
    document.body.removeChild(ta)
    return okCopy
  } catch {
    return false
  }
}

async function onCopyCommand(cmd: string) {
  if (cmd === 'view') {
    await openSqlPreview()
    return
  }
  const conn = activeConn.value
  const label = KIND_LABELS[cmd]
  const group = GROUP_BY_KIND[cmd]
  if (!conn || !label || !group) return
  const changes = buildChangesPayload()
  if (!hasAnyOperation(changes)) {
    ElMessage.warning(`没有可复制的 ${label} 语句`)
    return
  }
  previewing.value = true
  try {
    const set = await databaseApi.previewChanges(conn.id, changes)
    const items = set[group] || []
    if (!items.length) {
      ElMessage.warning(`没有可复制的 ${label} 语句`)
      return
    }
    if (await copyText(items.join('\n'))) {
      ElMessage.success(`已复制 ${label} 语句`)
    } else {
      ElMessage.error('复制失败，请手动复制')
    }
  } catch (e: any) {
    ElMessage.error(e?.message || '生成语句失败')
  } finally {
    previewing.value = false
  }
}

async function openSqlPreview() {
  const conn = activeConn.value
  if (!conn) return
  const changes = buildChangesPayload()
  if (!hasAnyOperation(changes)) {
    ElMessage.warning('没有可生成的更改语句')
    return
  }
  previewing.value = true
  try {
    sqlPreviewSet.value = await databaseApi.previewChanges(conn.id, changes)
    sqlDialogVisible.value = true
  } catch (e: any) {
    ElMessage.error(e?.message || '生成语句失败')
  } finally {
    previewing.value = false
  }
}

async function copySection(kind: keyof DatabaseStatementSet, label: string) {
  const items = sqlPreviewSet.value?.[kind] || []
  if (!items.length) {
    ElMessage.warning(`没有可复制的 ${label} 语句`)
    return
  }
  if (await copyText(items.join('\n'))) {
    ElMessage.success(`已复制 ${label} 语句`)
  } else {
    ElMessage.error('复制失败，请手动复制')
  }
}

onMounted(() => {
  loadWorkspacePrefs()
  loadConnections()
})

onBeforeUnmount(() => {
  stopSplitResize()
})
</script>

<template>
  <div class="db-page">
    <div class="pr-page-head db-head">
      <div>
        <h2 class="pr-title">数据库</h2>
        <p class="pr-subtitle">MySQL 连接与 SQL 查询</p>
      </div>
      <div class="db-head-actions">
        <div class="workspace-switch" role="group" aria-label="工作区布局">
          <el-tooltip
            v-for="mode in WORKSPACE_MODES"
            :key="mode.value"
            :content="mode.hint"
            placement="bottom"
          >
            <button
              type="button"
              class="ws-btn"
              :class="{ active: workspaceMode === mode.value }"
              :aria-pressed="workspaceMode === mode.value"
              @click="setWorkspaceMode(mode.value)"
            >
              <el-icon>
                <GridIcon v-if="mode.value === 'split'" />
                <EditPen v-else-if="mode.value === 'editor'" />
                <Tickets v-else />
              </el-icon>
              <span>{{ mode.label }}</span>
            </button>
          </el-tooltip>
        </div>
        <el-button type="primary" :icon="Plus" @click="openCreate">新增数据库</el-button>
      </div>
    </div>

    <div class="db-body">
      <!-- 左侧：连接与库表浏览 -->
      <aside class="pr-card db-side">
        <div class="side-connections" :class="{ 'side-connections-full': !activeConn }">
          <div class="side-head">
            <span class="side-title">连接</span>
            <span class="side-count">{{ connections.length }}</span>
          </div>
          <div v-loading="loadingConnections" class="conn-list">
            <div v-if="!connections.length && !loadingConnections" class="side-empty">
              还没有数据库连接
            </div>
            <div
              v-for="conn in connections"
              :key="conn.id"
              class="conn-item"
              :class="{ active: activeConn?.id === conn.id }"
              @click="selectConnection(conn)"
            >
              <div class="conn-main">
                <div class="conn-name">{{ conn.name }}</div>
                <div class="conn-meta">
                  <span class="conn-type">{{ dialectLabel(conn.type) }}</span>
                  · {{ conn.host }}:{{ conn.port }}<span v-if="conn.database"> · {{ conn.database }}</span>
                </div>
              </div>
              <div class="conn-actions" @click.stop>
                <el-button
                  link
                  size="small"
                  type="primary"
                  :loading="testingId === conn.id"
                  @click="testConnection(conn)"
                >
                  测试
                </el-button>
                <el-button link size="small" type="primary" @click="openEdit(conn)">编辑</el-button>
                <el-button link size="small" type="danger" @click="removeConnection(conn)">删除</el-button>
              </div>
            </div>
          </div>
        </div>

        <div v-if="activeConn" class="side-tables">
          <div class="side-head">
            <span class="side-title">库表</span>
          </div>
          <el-select
            v-model="activeSchema"
            size="small"
            :placeholder="`选择${activeDialectMeta.databaseLabel}`"
            class="schema-select"
            @change="onSchemaChange"
          >
            <el-option v-for="s in schemas" :key="s" :label="s" :value="s" />
          </el-select>
          <div class="table-tools">
            <el-input v-model="tableFilter" size="small" placeholder="过滤表名" clearable :prefix-icon="Search" />
            <el-button
              size="small"
              :icon="Refresh"
              circle
              :loading="loadingTables"
              title="刷新表列表"
              @click="loadTables"
            />
          </div>
          <div v-loading="loadingTables" class="table-list">
            <div v-if="!filteredTables.length && !loadingTables" class="side-empty">
              {{ activeSchema ? '暂无数据表' : '请先选择数据库' }}
            </div>
            <div
              v-for="t in filteredTables"
              :key="t"
              class="table-item"
              :title="t"
              @click="openTable(t)"
            >
              <el-icon class="table-icon"><GridIcon /></el-icon>
              <span class="table-name">{{ t }}</span>
            </div>
          </div>
        </div>
      </aside>

      <!-- 右侧：SQL 编辑器 + 结果（可拖拽分隔 / 切换专注模式） -->
      <section
        ref="workspaceRef"
        class="db-workspace"
        :class="[`mode-${workspaceMode}`, { resizing }]"
        :style="workspaceStyle"
      >
        <div v-show="workspaceMode !== 'result'" class="pr-card sql-card">
          <div class="sql-toolbar">
            <span class="toolbar-meta">
              当前库：<span class="db-chip">{{ activeSchema || '未选择' }}</span>
            </span>
            <span class="limit-label">
              最大行数
              <el-select v-model="limit" size="small">
                <el-option v-for="n in LIMIT_OPTIONS" :key="n" :label="String(n)" :value="n" />
              </el-select>
            </span>
            <el-tooltip
              content="顺序：同一连接按顺序执行，支持事务/变量/临时表；并行：每条语句独立连接并发执行"
              placement="top"
            >
              <span class="limit-label mode-label">
                执行方式
                <el-radio-group v-model="execMode" size="small">
                  <el-radio-button value="sequential">顺序</el-radio-button>
                  <el-radio-button value="parallel">并行</el-radio-button>
                </el-radio-group>
              </span>
            </el-tooltip>
            <span class="spacer" />
            <span class="shortcut">Ctrl/⌘+Enter 全部 · Ctrl/⌘+Shift+Enter 当前</span>
            <el-button size="small" :disabled="!activeConn" @click="clearEditor">清空</el-button>
            <el-button
              size="small"
              :disabled="!activeConn || executing"
              title="执行光标所在语句（Ctrl/⌘+Shift+Enter）"
              @click="executeCurrentStatement"
            >
              当前语句
            </el-button>
            <el-button
              size="small"
              :disabled="!activeConn || executing"
              title="执行编辑器中选中的 SQL"
              @click="executeSelection"
            >
              选中
            </el-button>
            <el-button
              type="primary"
              size="small"
              :icon="VideoPlay"
              :loading="executing"
              :disabled="!activeConn"
              title="执行全部语句（Ctrl/⌘+Enter）"
              @click="executeQuery"
            >
              执行全部
            </el-button>
            <el-button v-if="executing" type="danger" plain size="small" @click="stopExecution">停止</el-button>
          </div>

          <div ref="editorShellRef" class="sql-editor-shell">
            <div class="sql-editor-wrap">
              <pre ref="highlightRef" class="sql-highlight" aria-hidden="true" v-html="highlightedSQL"></pre>
              <textarea
                ref="textareaRef"
                class="sql-input"
                :value="sqlText"
                spellcheck="false"
                autocomplete="off"
                autocapitalize="off"
                wrap="soft"
                placeholder="输入 SQL，支持分号分隔多条语句；输入关键字自动提示，Ctrl/⌘ + Enter 执行"
                @input="onEditorInput"
                @scroll="syncEditorScroll"
                @keydown="onEditorKeydown"
                @click="onEditorClick"
                @blur="closeSuggestions"
              ></textarea>
            </div>
            <div
              v-if="suggestions.length"
              class="sql-suggest"
              :style="{ top: suggestionPos.top + 'px', left: suggestionPos.left + 'px' }"
            >
              <div
                v-for="(item, idx) in suggestions"
                :key="item.kind + ':' + item.label"
                class="sql-suggest-item"
                :class="{ active: idx === suggestionIndex }"
                @mousedown.prevent="acceptSuggestion(item)"
                @mouseenter="suggestionIndex = idx"
              >
                <span class="suggest-main">
                  <span class="suggest-label">{{ item.label }}</span>
                  <span v-if="item.detail" class="suggest-detail">{{ item.detail }}</span>
                </span>
                <span class="suggest-kind" :class="item.kind">{{ kindLabel(item.kind) }}</span>
              </div>
              <div class="sql-suggest-foot">↑↓ 选择 · Enter/Tab 补全 · Esc 关闭</div>
            </div>
          </div>
          <el-alert
            v-if="errorMsg"
            class="sql-error"
            type="error"
            :title="errorMsg"
            show-icon
            :closable="false"
          />
        </div>

        <div
          v-show="workspaceMode === 'split'"
          ref="splitHandleRef"
          class="split-handle"
          role="separator"
          aria-orientation="horizontal"
          aria-label="调整 SQL 编辑区与查询结果区高度"
          :aria-valuemin="Math.round(MIN_EDITOR_RATIO * 100)"
          :aria-valuemax="Math.round(MAX_EDITOR_RATIO * 100)"
          :aria-valuenow="Math.round(editorRatio * 100)"
          tabindex="0"
          title="拖拽调整编辑区与结果区高度，双击恢复默认"
          @pointerdown="onSplitPointerDown"
          @pointermove="onSplitPointerMove"
          @pointerup="stopSplitResize"
          @pointercancel="stopSplitResize"
          @dblclick="resetEditorRatio"
          @keydown="onSplitKeydown"
        >
          <span class="split-grip" aria-hidden="true"><i></i><i></i><i></i></span>
        </div>

        <div v-show="workspaceMode !== 'editor'" v-loading="executing" class="pr-card result-card">
          <template v-if="!batchResult">
            <div class="result-empty">
              {{ executing ? '正在执行…' : '在左侧选择数据库连接与数据表，或在上方输入 SQL 后执行（支持分号分隔多条语句并行执行）' }}
            </div>
          </template>
          <template v-else>
            <div v-if="slots.length > 1" class="batch-summary">
              <span>共 {{ batchResult.total }} 条语句</span>
              <span class="ok">成功 {{ batchResult.succeeded }}</span>
              <span v-if="batchResult.failed" class="fail">失败 {{ batchResult.failed }}</span>
              <span>总耗时 {{ batchResult.elapsedMs }} ms</span>
              <span class="mode-tag">{{ batchResult.mode === 'sequential' ? '顺序执行' : '并行执行' }}</span>
            </div>
            <div v-if="slots.length > 1" class="result-tabs">
              <button
                v-for="(slot, idx) in slots"
                :key="idx"
                type="button"
                class="result-tab"
                :class="{ active: idx === activeSlotIndex, error: slot.outcome.status === 'error' }"
                @click="switchSlot(idx)"
              >
                <span class="tab-index">#{{ idx + 1 }}</span>
                <span class="tab-status" :class="slot.outcome.status === 'error' ? 'error' : 'success'">
                  {{ slot.outcome.status === 'error' ? '失败' : '成功' }}
                </span>
                <span class="tab-sql">{{ sqlSnippet(slot.outcome.sql, 36) }}</span>
              </button>
            </div>

            <template v-if="activeSlot">
              <div class="statement-sql" :title="activeSlot.outcome.sql">{{ activeSlot.outcome.sql }}</div>
              <div class="result-bar">
                <div class="result-info">
                  <el-tag
                    size="small"
                    :type="activeSlot.outcome.status === 'error' ? 'danger' : 'success'"
                    effect="light"
                  >
                    {{ activeSlot.outcome.status === 'error' ? '执行失败' : '执行成功' }}
                  </el-tag>
                  <span class="result-meta">{{ slotSummary(activeSlot.outcome) }}</span>
                  <template v-if="activeResult && activeResult.statementType === 'query'">
                    <span v-if="activeResult.truncated" class="truncated-tip">
                      已截断，仅显示前 {{ activeResult.rowCount }} 行
                    </span>
                    <el-tag
                      v-if="activeResult.editable"
                      size="small"
                      type="success"
                      effect="light"
                      class="editable-tag"
                    >
                      表: {{ activeResult.table }} · 主键: {{ activeResult.primaryKeys.join(', ') }}
                    </el-tag>
                    <span v-else-if="activeResult.editableReason" class="editable-reason">
                      {{ activeResult.editableReason }}
                    </span>
                  </template>
                </div>
                <div v-if="activeResult && activeResult.editable" class="result-actions">
                  <el-button size="small" :icon="Plus" @click="addNewRow">新增行</el-button>
                  <el-button size="small" @click="resetChanges">重置修改</el-button>
                  <el-button
                    size="small"
                    type="primary"
                    :disabled="!hasChanges"
                    :loading="saving"
                    @click="saveChanges"
                  >
                    保存更改
                  </el-button>
                  <el-dropdown trigger="click" :disabled="previewing" @command="onCopyCommand">
                    <el-button size="small" :loading="previewing">
                      <el-icon class="btn-icon"><CopyDocument /></el-icon>
                      复制 SQL
                      <el-icon class="el-icon--right"><ArrowDown /></el-icon>
                    </el-button>
                    <template #dropdown>
                      <el-dropdown-menu>
                        <el-dropdown-item command="update">复制 UPDATE 语句</el-dropdown-item>
                        <el-dropdown-item command="insert">复制 INSERT 语句</el-dropdown-item>
                        <el-dropdown-item command="delete">复制 DELETE 语句</el-dropdown-item>
                        <el-dropdown-item command="view" divided>查看全部 SQL</el-dropdown-item>
                      </el-dropdown-menu>
                    </template>
                  </el-dropdown>
                </div>
              </div>

              <template v-if="activeSlot.outcome.status === 'error'">
                <el-alert
                  type="error"
                  :title="activeSlot.outcome.error || 'SQL 执行失败'"
                  show-icon
                  :closable="false"
                />
              </template>
              <template
                v-else-if="activeResult && activeResult.statementType === 'query' && activeResult.columns.length"
              >
                <div class="grid-toolbar">
                  <el-input
                    v-model="activeFilter"
                    size="small"
                    placeholder="筛选当前结果"
                    clearable
                    :prefix-icon="Search"
                    class="grid-filter"
                  />
                  <el-button size="small" :disabled="!selection" @click="copySelection">复制</el-button>
                  <el-button
                    size="small"
                    :disabled="!activeResult.editable || !selection"
                    @click="pasteFromClipboard"
                  >
                    粘贴
                  </el-button>
                  <el-button size="small" :disabled="!selection" @click="openSelectedCellViewer">查看</el-button>
                  <span class="grid-hint">单击选中，Shift+单击选区域；Ctrl/⌘+C / V</span>
                  <span class="spacer" />
                  <el-button size="small" @click="exportCSV">导出 CSV</el-button>
                </div>
                <div
                  ref="gridWrapRef"
                  class="grid-wrap"
                  tabindex="0"
                  @keydown="onGridKeydown"
                  @paste="onGridPaste"
                >
                  <el-table
                    ref="tableRef"
                    :data="pagedRows"
                    border
                    scrollbar-always-on
                    height="100%"
                    row-key="key"
                    size="small"
                    empty-text="没有数据"
                    :row-class-name="rowClassName"
                    :cell-class-name="cellClassName"
                  >
                    <el-table-column label="#" width="60" align="center">
                      <template #default="{ $index }">
                        {{ (currentPage - 1) * pageSize + $index + 1 }}
                      </template>
                    </el-table-column>
                    <el-table-column
                      v-for="(col, colIndex) in activeResult.columns"
                      :key="col.name + '-' + colIndex"
                      :column-key="'col-' + colIndex"
                      min-width="140"
                    >
                      <template #header>
                        <el-tooltip
                          :content="(col.dataType || '未知类型') + ' · 点击排序'"
                          placement="top"
                          :show-after="300"
                        >
                          <span class="col-head sortable" @click="toggleSort(colIndex)">
                            <span class="col-name">{{ col.name }}</span>
                            <span v-if="col.primaryKey" class="pk-tag">PK</span>
                            <span v-if="col.readOnly" class="ro-tag">只读</span>
                            <span v-if="sortIndicator(colIndex)" class="sort-mark">{{ sortIndicator(colIndex) }}</span>
                          </span>
                        </el-tooltip>
                      </template>
                      <template #default="{ row }">
                        <template v-if="isEditing(row, colIndex)">
                          <el-input
                            :ref="setEditInput"
                            v-model="editValue"
                            size="small"
                            class="cell-input"
                            @keydown.enter.prevent="commitEdit"
                            @keydown.esc.stop.prevent="cancelEdit"
                            @blur="commitEdit"
                          />
                        </template>
                        <div
                          v-else
                          class="cell-wrap"
                          :class="{ 'cell-readonly': col.readOnly || !activeResult.editable || row.deleted }"
                          :title="cellTitle(row, colIndex)"
                          @click="selectCell(row, colIndex, $event)"
                          @dblclick="onCellDblClick(row, colIndex, col)"
                        >
                          <span v-if="row.cells[colIndex] === null" class="null-cell">NULL</span>
                          <span v-else class="cell-text">{{ row.cells[colIndex] }}</span>
                        </div>
                      </template>
                    </el-table-column>
                    <el-table-column
                      v-if="activeResult.editable"
                      label="操作"
                      width="92"
                      fixed="right"
                      align="center"
                    >
                      <template #default="{ row }">
                        <el-button v-if="row.isNew" link type="danger" size="small" @click="removeNewRow(row)">
                          移除
                        </el-button>
                        <el-button
                          v-else-if="row.deleted"
                          link
                          type="primary"
                          size="small"
                          @click="toggleDelete(row)"
                        >
                          撤销
                        </el-button>
                        <el-button v-else link type="danger" size="small" @click="toggleDelete(row)">
                          删除
                        </el-button>
                      </template>
                    </el-table-column>
                  </el-table>
                </div>
                <div class="grid-footer">
                  <span class="grid-count">
                    <template v-if="activeProcessedRows.length">
                      第 {{ pageRangeStart }}–{{ pageRangeEnd }} 行 / 共 {{ activeProcessedRows.length }} 行
                    </template>
                    <template v-else>共 0 行</template>
                    <template v-if="activeFilter">
                      · 已筛选（原始 {{ activeSlot.gridRows.length }} 行）
                    </template>
                  </span>
                  <el-pagination
                    v-model:current-page="currentPage"
                    v-model:page-size="pageSize"
                    :total="activeProcessedRows.length"
                    :page-sizes="PAGE_SIZE_OPTIONS"
                    :pager-count="5"
                    layout="sizes, prev, pager, next, jumper"
                    size="small"
                    @size-change="onPageSizeChange"
                  />
                </div>
              </template>
              <div v-else class="result-empty">执行成功，无结果集</div>
            </template>
          </template>
        </div>
      </section>
    </div>

    <!-- 连接新增/编辑弹窗 -->
    <el-dialog
      v-model="dialog.visible"
      :title="dialog.form.id ? '编辑数据库连接' : '新增数据库'"
      width="520px"
    >
      <el-form label-width="96px">
        <el-form-item label="名称" required>
          <el-input v-model="dialog.form.name" maxlength="64" placeholder="例如：生产主库" />
        </el-form-item>
        <el-form-item label="数据库类型" required>
          <el-select v-model="dialog.form.type" class="dialect-select" @change="onDialogTypeChange">
            <el-option v-for="d in DIALECTS" :key="d.value" :label="d.label" :value="d.value" />
          </el-select>
        </el-form-item>
        <el-form-item label="主机地址" required>
          <el-input v-model="dialog.form.host" placeholder="127.0.0.1" />
        </el-form-item>
        <el-form-item label="端口" required>
          <el-input-number v-model="dialog.form.port" :min="1" :max="65535" controls-position="right" />
        </el-form-item>
        <el-form-item label="用户名" required>
          <el-input v-model="dialog.form.username" :placeholder="currentDialogMeta.usernamePlaceholder" />
        </el-form-item>
        <el-form-item label="密码">
          <el-input
            v-model="dialog.form.password"
            type="password"
            show-password
            :placeholder="dialog.hasSavedPassword ? '已保存，留空保持不变' : '数据库密码'"
          />
        </el-form-item>
        <el-form-item :label="currentDialogMeta.databaseLabel">
          <el-input v-model="dialog.form.database" :placeholder="currentDialogMeta.databasePlaceholder" />
        </el-form-item>
        <el-form-item label="备注">
          <el-input v-model="dialog.form.remark" placeholder="选填" />
        </el-form-item>
      </el-form>
      <el-alert v-if="dialog.testResult" :title="dialog.testResult" type="success" :closable="false" class="test-alert" />
      <template #footer>
        <el-button :loading="dialog.testing" @click="testDialogConnection">测试连接</el-button>
        <el-button @click="dialog.visible = false">取消</el-button>
        <el-button type="primary" :loading="dialog.saving" @click="saveConnection">保存</el-button>
      </template>
    </el-dialog>

    <!-- 待执行 SQL 预览 -->
    <el-dialog v-model="sqlDialogVisible" title="待执行的 SQL" width="760px">
      <div v-if="sqlPreviewSet" class="sql-preview">
        <div v-for="section in sqlSections" :key="section.kind" class="sql-section">
          <div class="sql-section-head">
            <span class="sql-section-title">{{ section.label }}</span>
            <el-button
              size="small"
              link
              type="primary"
              :disabled="!section.items.length"
              @click="copySection(section.kind, section.label)"
            >
              复制
            </el-button>
          </div>
          <pre v-if="section.items.length" class="pr-log">{{ section.items.join('\n') }}</pre>
          <div v-else class="sql-empty">无 {{ section.label }} 语句</div>
        </div>
      </div>
      <template #footer>
        <el-button @click="sqlDialogVisible = false">关闭</el-button>
      </template>
    </el-dialog>

    <!-- 单元格内容查看（长文本 / JSON） -->
    <el-dialog v-model="cellViewer.visible" :title="'单元格内容 - ' + cellViewer.title" width="680px">
      <div class="cell-viewer-meta">
        <el-tag v-if="cellViewer.pretty" size="small" type="success" effect="light">JSON 已格式化</el-tag>
      </div>
      <pre class="cell-viewer-pre">{{ cellViewer.value }}</pre>
      <template #footer>
        <el-button @click="cellViewer.visible = false">关闭</el-button>
        <el-button type="primary" @click="copyCellViewer">复制内容</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
.db-page {
  height: calc(100vh - 60px);
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 16px 20px 18px;
  overflow: hidden;
}

.db-head {
  margin-bottom: 0;
  align-items: center;
  flex-shrink: 0;
}

.db-head-actions {
  display: flex;
  align-items: center;
  gap: 12px;
}

.workspace-switch {
  display: inline-flex;
  align-items: center;
  gap: 2px;
  padding: 2px;
  border: 1px solid var(--pr-line);
  border-radius: 8px;
  background: #eef1f6;
}

.ws-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 4px 9px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: var(--pr-sub);
  font-size: 12px;
  line-height: 1.4;
  cursor: pointer;
  transition: background-color 0.15s ease, color 0.15s ease, box-shadow 0.15s ease;
}

.ws-btn:hover {
  color: var(--pr-brand);
}

.ws-btn.active {
  background: #fff;
  color: var(--pr-brand);
  font-weight: 600;
  box-shadow: 0 1px 2px rgba(15, 23, 42, 0.08);
}

.ws-btn:focus-visible {
  outline: none;
  box-shadow: 0 0 0 2px rgba(47, 107, 255, 0.22);
}

.ws-btn .el-icon {
  font-size: 13px;
}

.db-body {
  flex: 1;
  min-height: 0;
  display: flex;
  gap: 12px;
}

.db-side {
  width: 280px;
  flex-shrink: 0;
  padding: 14px;
  display: flex;
  flex-direction: column;
  gap: 12px;
  overflow: hidden;
}

.side-connections {
  display: flex;
  flex-direction: column;
  min-height: 0;
  max-height: 42%;
}

.side-connections-full {
  max-height: none;
  flex: 1;
}

.side-tables {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  border-top: 1px solid var(--pr-line);
  padding-top: 12px;
}

.side-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 8px;
  flex-shrink: 0;
}

.side-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--pr-sub);
  letter-spacing: 0.3px;
}

.side-count {
  font-size: 11px;
  color: var(--pr-sub);
}

.conn-list {
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-height: 0;
}

.conn-item {
  border: 1px solid var(--pr-line);
  border-radius: 9px;
  padding: 8px 10px;
  cursor: pointer;
  transition: border-color 0.15s ease, background-color 0.15s ease;
}

.conn-item:hover {
  border-color: #c8d6ff;
  background: #fafbff;
}

.conn-item.active {
  border-color: var(--pr-brand);
  background: var(--pr-brand-soft);
}

.conn-main {
  min-width: 0;
}

.conn-name {
  font-size: 13px;
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.conn-meta {
  font-size: 11px;
  color: var(--pr-sub);
  margin-top: 3px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.conn-type {
  color: #2f6bff;
  font-weight: 500;
}

.dialect-select {
  width: 100%;
}

.conn-actions {
  display: flex;
  gap: 2px;
  margin-top: 4px;
}

.conn-actions .el-button + .el-button {
  margin-left: 0;
}

.side-empty {
  font-size: 12px;
  color: #9aa1ae;
  padding: 10px 2px;
  text-align: center;
}

.schema-select {
  width: 100%;
  margin-bottom: 8px;
  flex-shrink: 0;
}

.table-tools {
  display: flex;
  gap: 6px;
  margin-bottom: 8px;
  flex-shrink: 0;
}

.table-tools .el-input {
  flex: 1;
}

.table-list {
  flex: 1;
  min-height: 80px;
  overflow-y: auto;
}

.table-item {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 8px;
  border-radius: 7px;
  cursor: pointer;
  font-size: 12.5px;
}

.table-item:hover {
  background: var(--pr-brand-soft);
  color: var(--pr-brand);
}

.table-icon {
  color: #9aa1ae;
  font-size: 12px;
  flex-shrink: 0;
}

.table-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.db-workspace {
  --editor-pct: 36%;
  flex: 1;
  min-width: 0;
  min-height: 0;
  display: grid;
  grid-template-rows: minmax(190px, calc(var(--editor-pct) - 6px)) 12px minmax(200px, 1fr);
  overflow: hidden;
}

.db-workspace.mode-editor,
.db-workspace.mode-result {
  grid-template-rows: minmax(0, 1fr);
}

.db-workspace.resizing {
  cursor: row-resize;
}

.split-handle {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  cursor: row-resize;
  outline: none;
  touch-action: none;
  user-select: none;
}

.split-handle::before {
  content: '';
  position: absolute;
  left: 0;
  right: 0;
  top: 50%;
  height: 1px;
  background: var(--pr-line);
  transform: translateY(-50%);
  transition: background-color 0.15s ease;
}

.split-handle:hover::before,
.split-handle:focus-visible::before,
.db-workspace.resizing .split-handle::before {
  background: var(--pr-brand);
}

.split-grip {
  position: relative;
  z-index: 1;
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 3px 10px;
  border: 1px solid var(--pr-line);
  border-radius: 999px;
  background: #fff;
  box-shadow: 0 1px 2px rgba(15, 23, 42, 0.08);
  transition: border-color 0.15s ease, box-shadow 0.15s ease;
}

.split-grip i {
  width: 3px;
  height: 3px;
  border-radius: 50%;
  background: #b3bac7;
  transition: background-color 0.15s ease;
}

.split-handle:hover .split-grip,
.split-handle:focus-visible .split-grip,
.db-workspace.resizing .split-grip {
  border-color: var(--pr-brand);
  box-shadow: 0 1px 4px rgba(47, 107, 255, 0.22);
}

.split-handle:hover .split-grip i,
.split-handle:focus-visible .split-grip i,
.db-workspace.resizing .split-grip i {
  background: var(--pr-brand);
}

.split-handle:focus-visible .split-grip {
  box-shadow: 0 0 0 2px rgba(47, 107, 255, 0.22);
}

.sql-card {
  padding: 10px 12px;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
  overflow: hidden;
}

.sql-toolbar {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}

.sql-toolbar .spacer {
  flex: 1;
}

.toolbar-meta {
  font-size: 12px;
  color: var(--pr-sub);
}

.db-chip {
  display: inline-block;
  padding: 2px 8px;
  border-radius: 6px;
  background: #f1f4fa;
  color: #3d4658;
  font-size: 12px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.limit-label {
  font-size: 12px;
  color: var(--pr-sub);
  display: flex;
  align-items: center;
  gap: 6px;
}

.limit-label .el-select {
  width: 84px;
}

.mode-label {
  gap: 6px;
}

.batch-summary .mode-tag {
  font-size: 11px;
  padding: 1px 6px;
  border-radius: 4px;
  background: #eef3ff;
  color: #1d4ed8;
}

.shortcut {
  font-size: 11px;
  color: #9aa1ae;
}

/* ---------- SQL 高亮编辑器 ---------- */

.sql-editor-shell {
  position: relative;
  flex: 1;
  min-height: 0;
  display: flex;
}

.sql-editor-wrap {
  position: relative;
  flex: 1;
  min-height: 0;
  height: 100%;
  overflow: hidden;
  border: 1px solid #dcdfe6;
  border-radius: 6px;
  background: #fff;
}

.sql-error {
  flex-shrink: 0;
}

.sql-editor-wrap:focus-within {
  border-color: var(--el-color-primary);
}

.sql-highlight,
.sql-input {
  position: absolute;
  inset: 0;
  margin: 0;
  padding: 10px 12px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 13px;
  line-height: 1.65;
  letter-spacing: 0;
  white-space: pre-wrap;
  word-break: break-word;
  overflow-wrap: break-word;
  tab-size: 2;
  box-sizing: border-box;
}

.sql-highlight {
  overflow: hidden;
  pointer-events: none;
  color: #1f2430;
}

.sql-highlight :deep(.sql-kw) {
  color: #1d4ed8;
  font-weight: 600;
}

.sql-highlight :deep(.sql-str) {
  color: #0f766e;
}

.sql-highlight :deep(.sql-comment) {
  color: #8a94a6;
  font-style: italic;
}

.sql-highlight :deep(.sql-num) {
  color: #b45309;
}

.sql-highlight :deep(.sql-ident) {
  color: #7c3aed;
}

.sql-input {
  width: 100%;
  height: 100%;
  border: 0;
  outline: none;
  resize: none;
  background: transparent;
  color: transparent;
  caret-color: #1f2430;
  overflow: auto;
}

.sql-input::placeholder {
  color: #9aa1ae;
  opacity: 1;
}

.sql-input::selection {
  background: rgba(47, 107, 255, 0.22);
}

.sql-suggest {
  position: absolute;
  z-index: 20;
  min-width: 230px;
  max-width: 360px;
  max-height: 260px;
  overflow-y: auto;
  background: #fff;
  border: 1px solid #dcdfe6;
  border-radius: 8px;
  box-shadow: 0 8px 24px rgba(15, 23, 42, 0.14);
  padding: 4px;
}

.sql-suggest-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 5px 10px;
  border-radius: 5px;
  cursor: pointer;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12.5px;
  color: #1f2430;
}

.sql-suggest-item.active {
  background: var(--pr-brand-soft);
  color: var(--pr-brand);
}

.suggest-main {
  display: flex;
  align-items: baseline;
  gap: 8px;
  min-width: 0;
  overflow: hidden;
}

.suggest-label {
  font-weight: 600;
  letter-spacing: 0.3px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.suggest-detail {
  font-size: 11px;
  color: #9aa1ae;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.suggest-kind {
  flex-shrink: 0;
  font-family: inherit;
  font-size: 10px;
  padding: 1px 5px;
  border-radius: 4px;
  background: #eef1f6;
  color: #6b7280;
}

.suggest-kind.keyword {
  background: #eef3ff;
  color: #1d4ed8;
}

.suggest-kind.table {
  background: #eaf6ee;
  color: #1f7a45;
}

.suggest-kind.column {
  background: #fff4e5;
  color: #b26a00;
}

.suggest-kind.schema {
  background: #f3e8ff;
  color: #7c3aed;
}

.sql-suggest-foot {
  margin-top: 2px;
  padding: 4px 8px 2px;
  border-top: 1px dashed var(--pr-line);
  font-size: 10.5px;
  color: #9aa1ae;
  white-space: nowrap;
}

/* ---------- 结果卡片 ---------- */

.result-card {
  flex: 1;
  min-height: 0;
  padding: 10px 12px;
  display: flex;
  flex-direction: column;
  gap: 8px;
  overflow-x: hidden;
  overflow-y: auto;
  overscroll-behavior: contain;
  scrollbar-width: thin;
  scrollbar-color: #c3cad6 transparent;
}

.result-card::-webkit-scrollbar {
  width: 8px;
  height: 8px;
}

.result-card::-webkit-scrollbar-thumb {
  border-radius: 4px;
  background: #c3cad6;
}

.result-card::-webkit-scrollbar-thumb:hover {
  background: #a9b3c2;
}

.result-card::-webkit-scrollbar-track {
  background: transparent;
}

.batch-summary {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  flex-shrink: 0;
  font-size: 12.5px;
  color: #3d4658;
}

.batch-summary .ok {
  color: #1f7a45;
}

.batch-summary .fail {
  color: var(--pr-danger);
}

.result-tabs {
  display: flex;
  gap: 6px;
  overflow-x: auto;
  padding-bottom: 2px;
  flex-shrink: 0;
}

.result-tab {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  max-width: 280px;
  padding: 5px 10px;
  border: 1px solid var(--pr-line);
  border-radius: 8px;
  background: #fafbfe;
  color: #3d4658;
  font-size: 12px;
  white-space: nowrap;
  cursor: pointer;
}

.result-tab:hover {
  border-color: #c8d6ff;
}

.result-tab.active {
  border-color: var(--pr-brand);
  background: var(--pr-brand-soft);
  color: var(--pr-brand);
}

.result-tab.error {
  border-color: #f3c2c2;
}

.result-tab.active.error {
  border-color: var(--pr-danger);
  background: #fdf0f0;
  color: var(--pr-danger);
}

.tab-index {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-weight: 700;
}

.tab-status {
  font-size: 10.5px;
  padding: 1px 5px;
  border-radius: 4px;
  flex-shrink: 0;
}

.tab-status.success {
  background: #eaf6ee;
  color: #1f7a45;
}

.tab-status.error {
  background: #fdecec;
  color: #b42318;
}

.tab-sql {
  overflow: hidden;
  text-overflow: ellipsis;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.statement-sql {
  flex-shrink: 0;
  padding: 4px 8px;
  border-radius: 6px;
  background: #f7f8fb;
  color: var(--pr-sub);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.result-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  flex-shrink: 0;
}

.result-info {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  font-size: 12.5px;
  color: #3d4658;
}

.result-meta {
  color: var(--pr-sub);
}

.truncated-tip {
  font-size: 11.5px;
  color: #9a5b00;
  background: #fff4e5;
  padding: 2px 7px;
  border-radius: 5px;
}

.editable-reason {
  font-size: 11.5px;
  color: #9aa1ae;
}

.result-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.result-actions .el-button + .el-button {
  margin-left: 0;
}

.btn-icon {
  margin-right: 4px;
}

.grid-toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  flex-shrink: 0;
}

.grid-toolbar .el-button + .el-button {
  margin-left: 0;
}

.grid-toolbar .spacer {
  flex: 1;
}

.grid-filter {
  width: 190px;
}

.grid-hint {
  font-size: 11px;
  color: #9aa1ae;
}

.grid-wrap {
  flex: 1 0 220px;
  min-height: 220px;
  overflow: hidden;
  outline: none;
  overscroll-behavior: contain;
}

:deep(.grid-wrap .el-scrollbar__bar) {
  z-index: 3;
}

:deep(.grid-wrap .el-scrollbar__thumb) {
  background-color: rgba(144, 147, 153, 0.45);
}

:deep(.grid-wrap .el-scrollbar__thumb:hover) {
  background-color: rgba(100, 116, 139, 0.65);
}

.grid-wrap:focus-visible {
  box-shadow: 0 0 0 2px rgba(47, 107, 255, 0.18);
  border-radius: 6px;
}

.grid-footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-shrink: 0;
  flex-wrap: wrap;
}

.grid-count {
  font-size: 12px;
  color: var(--pr-sub);
}

.result-empty {
  flex: 1;
  display: flex;
  align-items: center;
  justify-content: center;
  color: #9aa1ae;
  font-size: 13px;
  min-height: 140px;
}

.cell-wrap {
  min-height: 22px;
  width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  cursor: cell;
  user-select: none;
}

.cell-wrap.cell-readonly {
  cursor: default;
}

.cell-text {
  font-size: 12.5px;
}

.null-cell {
  color: #a0a6b1;
  font-style: italic;
  font-size: 12px;
}

.cell-input {
  width: 100%;
}

.col-head {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}

.col-head.sortable {
  cursor: pointer;
  user-select: none;
}

.sort-mark {
  margin-left: 2px;
  font-size: 10px;
  color: var(--pr-brand);
}

.col-name {
  font-weight: 600;
}

.pk-tag {
  font-size: 10px;
  line-height: 1;
  padding: 2px 4px;
  border-radius: 4px;
  background: #fff4e5;
  color: #b26a00;
  border: 1px solid #f5d9ae;
  font-weight: 600;
}

.ro-tag {
  font-size: 10px;
  line-height: 1;
  padding: 2px 4px;
  border-radius: 4px;
  background: #eef1f6;
  color: #6b7280;
  font-weight: 500;
}

:deep(.el-table__row.row-new > td.el-table__cell) {
  background-color: #eef6ff !important;
}

:deep(.el-table__row.row-deleted > td.el-table__cell) {
  background-color: #f7f8fa !important;
  color: #a0a6b1;
  text-decoration: line-through;
}

:deep(.el-table__row.row-deleted .null-cell) {
  text-decoration: line-through;
}

:deep(.el-table td.el-table__cell.cell-dirty) {
  background-color: #fff8e1 !important;
}

:deep(.el-table td.el-table__cell.cell-selected) {
  box-shadow: inset 0 0 0 1px rgba(47, 107, 255, 0.55);
}

:deep(.el-table td.el-table__cell.cell-selected:not(.cell-dirty)) {
  background-color: #eaf1ff !important;
}

.cell-viewer-meta {
  margin-bottom: 8px;
}

.cell-viewer-pre {
  margin: 0;
  padding: 12px 14px;
  max-height: 420px;
  overflow: auto;
  border-radius: 8px;
  background: #f7f8fb;
  border: 1px solid var(--pr-line);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12.5px;
  line-height: 1.7;
  white-space: pre-wrap;
  word-break: break-all;
}

.sql-section + .sql-section {
  margin-top: 14px;
}

.sql-section-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 6px;
}

.sql-section-title {
  font-size: 12.5px;
  font-weight: 600;
  color: #3d4658;
}

.sql-empty {
  font-size: 12px;
  color: #9aa1ae;
  padding: 8px 2px;
}

.test-alert {
  margin-top: 4px;
}

@media (max-width: 1100px) {
  .db-side {
    width: 240px;
  }
}
</style>
