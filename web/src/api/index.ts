import { createSHA256 } from 'hash-wasm'
import http from './http'
import { appBasePath } from '@/utils/base'

export interface User {
  id: number
  username: string
  displayName: string
  role: string
  otpEnabled: boolean
  serverScope: string
  parentId?: number | null
  status: string
  lastLoginAt?: string
  createdAt: string
}

export interface Server {
  id: number
  name: string
  env: 'dev' | 'test' | 'prod' | string
  host: string
  port: number
  username: string
  authType: 'key' | 'password' | string
  credentialRef: string
  status: string
  maxConcurrent: number
  remark: string
  hostKeyAlgo?: string
  hostKeyFingerprint?: string
  hostKeyPinnedAt?: string
  metrics?: ServerMetric | null
}

/** 部署目录所在文件系统的占用快照 */
export interface DirUsage {
  path: string
  totalMB: number
  usedMB: number
  pct: number
}

/** 服务器最近一次运行指标快照 */
export interface ServerMetric {
  id: number
  serverId: number
  status: string
  message: string
  hostname: string
  os: string
  uptimeSec: number
  cpuCores: number
  load1: number
  load5: number
  load15: number
  memTotalMB: number
  memUsedMB: number
  /** JSON 数组文本：[]DirUsage，用 parseDirUsage 解析 */
  dirUsage: string
  probeMode: string
  probedAt: string
}

/** 主机指纹采集结果 */
export interface HostKeyInfo {
  algo: string
  fingerprint: string
  pinned: boolean
  matched: boolean
}

/** 中控机 ~/.ssh 中的私钥候选（仅元数据，不含私钥内容） */
export interface LocalSSHKey {
  ref: string
  path: string
  keyType: string
  fingerprint: string
  usable: boolean
  reason?: string
}

/** 中控机私钥扫描结果 */
export interface LocalSSHKeyScan {
  dir: string
  keys: LocalSSHKey[]
}

/** 手动检测结果：指标快照 + 凭据自检 */
export interface ProbeResult {
  status: string
  message: string
  metric: ServerMetric
  credential: { ok: boolean; message: string }
  mode: string
}

export interface Directory {
  id: number
  serverId: number
  path: string
  owner: string
  allowOverwrite: boolean
  backupBeforeDeploy: boolean
  /** 干净替换：zip 解包时清理包内不存在的旧文件 */
  cleanReplace: boolean
  packageMode: 'unpack' | 'upload' | string
  keepReleases: number
  maxSizeMB: number
  remark: string
}

export interface Script {
  id: number
  name: string
  phase: 'precheck' | 'postdeploy' | string
  content: string
  timeoutSec: number
  runAs: string
  version: number
  description: string
}

export interface Package {
  id: number
  name: string
  kind: string
  size: number
  sha256: string
  /** 归属工作项目；0 表示部署向导上传 */
  projectId: number
  createdAt: string
}

export interface Task {
  id: number
  taskNo: string
  serverId: number
  serverName: string
  directoryId: number
  targetPath: string
  packageId: number
  packageName: string
  preScriptId?: number
  preScriptName: string
  preScriptVersion: number
  scriptId?: number
  scriptName: string
  scriptVersion: number
  projectId: number
  batchNo: string
  kind: 'deploy' | 'rollback' | string
  projectVersion: string
  remark: string
  operator: string
  status: string
  stage: string
  progress: number
  message: string
  otpVerified: boolean
  /** zip 发布的文件级差异清单 JSON（TaskManifest），非 zip 发布为空 */
  manifest: string
  startedAt?: string
  finishedAt?: string
  createdAt: string
}

/** zip 发布的文件级差异：随任务落库，任务详情展示 */
export interface TaskManifest {
  totalEntries: number
  added: number
  overwritten: number
  removed?: string[]
  truncated?: boolean
  cleanReplace: boolean
}

export interface TaskStep {
  id: number
  seq: number
  name: string
  status: string
  output: string
  startedAt?: string
  finishedAt?: string
}

/** 任务受理时固化的脚本快照：执行与展示均以快照为准 */
export interface TaskScriptSnapshot {
  id: number
  taskId: number
  phase: 'precheck' | 'postdeploy' | string
  scriptId: number
  name: string
  version: number
  content: string
  timeoutSec: number
  runAs: string
}

export interface AuditLog {
  id: number
  actor: string
  action: string
  target: string
  result: string
  ip: string
  taskNo: string
  otpVerified: boolean
  detail: string
  createdAt: string
}

export interface Page<T> {
  items: T[]
  total: number
  page: number
  pageSize: number
}

/** 概览里的服务器资源摘要行 */
export interface ServerMetricRow {
  serverName: string
  env: string
  status: string
  metric: ServerMetric | null
}

/** 单项健康检查结果：ok / warn 不影响可用性，fail 会整体返回 503 */
export interface HealthCheck {
  status: 'ok' | 'warn' | 'fail'
  detail?: string
  latencyMs?: number
  /** 结构化指标：包仓库为 usedMB/maxMB/pct，磁盘为 freeMB/totalMB/usedPct */
  metrics?: Record<string, number>
}

export interface HealthReport {
  status: 'ok' | 'degraded'
  version: string
  uptimeSec: number
  time: string
  checks: Record<string, HealthCheck>
}

export interface Overview {
  serverTotal: number
  serverOnline: number
  packageTotal: number
  deployMode: string
  serverMetrics: ServerMetricRow[]
  health: HealthReport
}

// ---------- 工作项目 ----------

export interface ProjectDir {
  id: number
  serverId: number
  serverName: string
  serverEnv: string
  path: string
  owner: string
  allowOverwrite: boolean
  backupBeforeDeploy: boolean
  /** 干净替换：zip 解包时清理包内不存在的旧文件 */
  cleanReplace: boolean
  packageMode: 'unpack' | 'upload' | string
  keepReleases: number
  maxSizeMB: number
  remark: string
}

export interface ProjectMemberInfo {
  id: number
  username: string
  displayName: string
  role: string
}

export interface Project {
  id: number
  name: string
  code: string
  description: string
  ownerId: number
  /** 上级项目 ID，空表示顶层；仅用于工作台树形分组 */
  parentId?: number | null
  scriptId?: number
  scriptName?: string
  version: string
  status: string
  createdAt: string
  updatedAt: string
  dirs: ProjectDir[]
  members: ProjectMemberInfo[]
}

export interface ProjectTaskBrief {
  id: number
  taskNo: string
  serverName: string
  targetPath: string
  status: string
  stage: string
  progress: number
  message: string
  /** 任务受理时固化的脚本名，空表示未绑定；用于工作台步骤节点展示 */
  preScriptName?: string
  scriptName?: string
}

export interface ProjectHistoryItem {
  batchNo: string
  kind: 'deploy' | 'rollback' | string
  projectVersion: string
  packageId: number
  packageName: string
  packageSize: number
  sha256: string
  operator: string
  remark: string
  status: 'running' | 'success' | 'failed' | 'canceled' | string
  createdAt: string
  tasks: ProjectTaskBrief[]
}

export interface PublishResult {
  batchNo: string
  version: string
  tasks: Task[]
}

const get = <T>(url: string, params?: Record<string, unknown>) =>
  http.get(url, { params }) as unknown as Promise<T>
const post = <T>(url: string, data?: unknown, config?: Record<string, unknown>) =>
  http.post(url, data, config) as unknown as Promise<T>
const put = <T>(url: string, data?: unknown) => http.put(url, data) as unknown as Promise<T>
const del = <T>(url: string) => http.delete(url) as unknown as Promise<T>

export const authApi = {
  login: (data: { username: string; password: string; otp?: string }) =>
    post<{ token: string; user: User }>('/auth/login', data),
  me: () => get<User>('/auth/me'),
  changePassword: (data: { oldPassword: string; newPassword: string; otp?: string }) =>
    post<{ updated: boolean }>('/auth/password', data),
  otpSetup: () => post<{ secret: string; otpauth: string; issuer: string; period: number }>('/auth/otp/setup'),
  otpActivate: (code: string) => post<{ enabled: boolean; recoveryCodes?: string[] }>('/auth/otp/activate', { code }),
  otpRebind: (code: string) =>
    post<{ secret: string; otpauth: string; issuer: string; period: number }>('/auth/otp/rebind', { code }),
  otpDisable: (code: string) => post<{ enabled: boolean }>('/auth/otp/disable', { code }),
  recoveryStatus: () => get<{ total: number; remaining: number }>('/auth/recovery-codes'),
  regenerateRecoveryCodes: (code: string) =>
    post<{ recoveryCodes: string[] }>('/auth/recovery-codes/regenerate', { code }),
}

export const serverApi = {
  list: () => get<Server[]>('/servers'),
  get: (id: number) => get<Server>(`/servers/${id}`),
  create: (data: Partial<Server>) => post<Server>('/servers', data),
  update: (id: number, data: Partial<Server>) => put<Server>(`/servers/${id}`, data),
  remove: (id: number) => del<{ deleted: boolean }>(`/servers/${id}`),
  ping: (id: number) => post<{ status: string; message: string; mode: string }>(`/servers/${id}/ping`),
  /** 即时采集运行指标（负载/内存/磁盘 + 凭据自检） */
  probe: (id: number) => post<ProbeResult>(`/servers/${id}/probe`),
  /** 采集目标机当前主机指纹（不改变登记状态） */
  probeHostKey: (id: number) => post<HostKeyInfo>(`/servers/${id}/hostkey/probe`),
  /** 清除已登记的主机指纹，下次连接重新自动信任（服务器重建场景） */
  clearHostKey: (id: number) => del<{ cleared: boolean }>(`/servers/${id}/hostkey`),
  /** 扫描中控机 packrund 运行账号的 ~/.ssh，返回可用私钥引用 */
  scanLocalSSHKeys: () => get<LocalSSHKeyScan>('/local-ssh-keys'),
}

export const directoryApi = {
  list: (serverId?: number) => get<Directory[]>('/directories', serverId ? { serverId } : undefined),
  create: (data: Partial<Directory>) => post<Directory>('/directories', data),
  update: (id: number, data: Partial<Directory>) => put<Directory>(`/directories/${id}`, data),
  remove: (id: number) => del<{ deleted: boolean }>(`/directories/${id}`),
}

export const scriptApi = {
  list: () => get<Script[]>('/scripts'),
  create: (data: Partial<Script>) => post<Script>('/scripts', data),
  update: (id: number, data: Partial<Script>) => put<Script>(`/scripts/${id}`, data),
  remove: (id: number) => del<{ deleted: boolean }>(`/scripts/${id}`),
}

/** 单包上限，与后端 maxPackageSize、Nginx client_max_body_size 保持一致 */
export const MAX_PACKAGE_BYTES = 512 * 1024 * 1024

/** 分片上传会话：received 是服务端已完成的分片下标，可用于断点续传 */
export interface UploadSession {
  uploadId: string
  chunkSize: number
  totalChunks: number
  received: number[] | null
  completed?: boolean
  package?: Package
}

interface QuickUploadResult {
  hit: boolean
  package?: Package
}

/** 哈希阶段占进度条的比例；剩余进度留给分片上传 */
const HASH_PROGRESS_SPAN = 5
const UPLOAD_TIMEOUT = 15 * 60 * 1000
const CHUNK_ATTEMPTS = 2

/** 生成本次上传的幂等令牌：同一文件的自动重试携带同一令牌，服务端按令牌恢复会话或返回原记录 */
export function newUploadToken(): string {
  if (typeof crypto !== 'undefined' && 'randomUUID' in crypto) {
    return crypto.randomUUID()
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

/** 流式计算 SHA-256：按 4MB 切片喂给 WASM，避免把 512MB 包一次性读入内存 */
async function sha256File(file: File, onProgress?: (pct: number) => void): Promise<string> {
  const hasher = await createSHA256()
  hasher.init()
  const step = 4 << 20
  for (let offset = 0; offset < file.size; offset += step) {
    const end = Math.min(offset + step, file.size)
    hasher.update(new Uint8Array(await file.slice(offset, end).arrayBuffer()))
    onProgress?.(Math.round((end / file.size) * 100))
  }
  return hasher.digest('hex')
}

function chunkLength(file: File, chunkSize: number, index: number): number {
  return Math.min(chunkSize, file.size - index * chunkSize)
}

async function uploadChunkWithRetry(
  uploadId: string,
  index: number,
  blob: Blob,
  onProgress: (loaded: number) => void,
): Promise<void> {
  for (let attempt = 0; ; attempt++) {
    try {
      await http.put(`/packages/uploads/${uploadId}/chunks/${index}`, blob, {
        headers: { 'Content-Type': 'application/octet-stream' },
        timeout: UPLOAD_TIMEOUT,
        onUploadProgress: (e) => {
          if (e.total) onProgress(e.loaded)
        },
      })
      return
    } catch (e: any) {
      if (attempt >= CHUNK_ATTEMPTS || !e?.retryable) throw e
      await sleep(600 * (attempt + 1))
    }
  }
}

/** 初始化会话 -> 续传缺失分片 -> 合并校验；同一令牌重试会从服务端返回的 received 继续 */
async function uploadChunked(
  file: File,
  sha256: string,
  token: string,
  projectId: number | undefined,
  onProgress?: (pct: number) => void,
  onSession?: (uploadId: string) => void,
): Promise<Package> {
  const session = await post<UploadSession>(
    '/packages/uploads',
    { name: file.name, size: file.size, sha256: sha256 || undefined, projectId },
    { headers: { 'X-Upload-Token': token }, timeout: 60 * 1000 },
  )
  onSession?.(session.uploadId)
  if (session.completed && session.package) {
    onProgress?.(100)
    return session.package
  }

  const received = new Set(session.received || [])
  const report = (uploaded: number) => {
    onProgress?.(HASH_PROGRESS_SPAN + Math.round((uploaded / file.size) * (100 - HASH_PROGRESS_SPAN)))
  }
  let uploadedBytes = 0
  for (let index = 0; index < session.totalChunks; index++) {
    if (received.has(index)) uploadedBytes += chunkLength(file, session.chunkSize, index)
  }
  report(uploadedBytes)

  for (let index = 0; index < session.totalChunks; index++) {
    if (received.has(index)) continue
    const length = chunkLength(file, session.chunkSize, index)
    const start = index * session.chunkSize
    await uploadChunkWithRetry(session.uploadId, index, file.slice(start, start + length), (loaded) => {
      report(uploadedBytes + Math.min(loaded, length))
    })
    uploadedBytes += length
    report(uploadedBytes)
  }

  return post<Package>(
    `/packages/uploads/${session.uploadId}/complete`,
    { sha256: sha256 || undefined },
    { headers: { 'X-Upload-Token': token }, timeout: UPLOAD_TIMEOUT },
  )
}

export const packageApi = {
  /** projectId 为空时返回全量；工作台传当前项目，部署向导传 0 只看向导上传 */
  list: (projectId?: number) => get<Package[]>('/packages', projectId === undefined ? undefined : { projectId }),
  remove: (id: number) => del<{ deleted: boolean }>(`/packages/${id}`),
  /**
   * 上传安装包：客户端先流式计算 SHA256，命中已有文件时秒传；
   * 未命中则按 8MB 分片上传，网络中断后重新初始化会从已完成分片继续。
   * 重试携带同一幂等令牌，服务端不会重复登记，也不会留下半截包文件。
   */
  upload: async (
    file: File,
    onProgress?: (pct: number) => void,
    options?: {
      projectId?: number
      retries?: number
      onRetry?: (attempt: number) => void
      /** 调用方持有的稳定幂等令牌；同一文件手动重试时复用，服务端据此续传分片并去重登记 */
      token?: string
      /** 失败时保留服务端上传会话，供用户稍后用同一令牌断点续传（默认失败即清理） */
      keepSessionOnError?: boolean
    },
  ): Promise<Package> => {
    const retries = options?.retries ?? 2
    const token = options?.token || newUploadToken()

    let sha256 = ''
    try {
      sha256 = await sha256File(file, (pct) =>
        onProgress?.(Math.round((pct / 100) * HASH_PROGRESS_SPAN)),
      )
    } catch {
      // 浏览器不支持 WASM 时降级为纯分片上传，由服务端在合并时计算摘要。
      sha256 = ''
    }

    if (sha256) {
      try {
        const quick = await post<QuickUploadResult>(
          '/packages/quick',
          { name: file.name, size: file.size, sha256, projectId: options?.projectId },
          { headers: { 'X-Upload-Token': token }, timeout: 60 * 1000 },
        )
        if (quick?.hit && quick.package) {
          onProgress?.(100)
          return quick.package
        }
      } catch {
        // 秒传探测失败不阻塞正常上传
      }
    }

    let uploadId = ''
    for (let attempt = 0; ; attempt++) {
      try {
        return await uploadChunked(file, sha256, token, options?.projectId, onProgress, (id) => (uploadId = id))
      } catch (e: any) {
        const sessionLost = e?.status === 404 || e?.status === 409
        if (attempt >= retries || (!e?.retryable && !sessionLost)) {
          if (uploadId && !options?.keepSessionOnError) {
            void post(
              `/packages/uploads/${uploadId}/abort`,
              {},
              { headers: { 'X-Upload-Token': token }, timeout: 10 * 1000 },
            ).catch(() => undefined)
          }
          throw e
        }
        options?.onRetry?.(attempt + 1)
        await sleep(800 * (attempt + 1))
      }
    }
  },
}

export const taskApi = {
  list: (params: Record<string, unknown>) => get<Page<Task>>('/tasks', params),
  get: (id: number) => get<{ task: Task; steps: TaskStep[]; scripts: TaskScriptSnapshot[] }>(`/tasks/${id}`),
  create: (data: {
    serverId: number
    directoryId: number
    packageId: number
    preScriptId?: number
    scriptId?: number
    otp?: string
  }) => post<Task>('/tasks', data),
  cancel: (id: number) => post<{ canceled: boolean }>(`/tasks/${id}/cancel`),
  resume: (id: number) => post<{ resumed: boolean }>(`/tasks/${id}/resume`, {}),
  markFailed: (id: number) => post<{ marked: boolean }>(`/tasks/${id}/mark-failed`, {}),
  remove: (id: number) => del<{ deleted: boolean }>(`/tasks/${id}`),
}

export const auditApi = {
  list: (params: Record<string, unknown>) => get<Page<AuditLog>>('/audit', params),
}

// ---------- 数据库（MySQL / PostgreSQL / Oracle / 达梦 / SQL Server 连接与 SQL 查询编辑） ----------

export type DatabaseDialect = 'mysql' | 'postgres' | 'oracle' | 'dm' | 'sqlserver'

export interface DatabaseConnection {
  id: number
  name: string
  type: DatabaseDialect | string
  host: string
  port: number
  username: string
  database: string
  remark: string
  hasPassword: boolean
  createdAt: string
  updatedAt: string
}

export interface DatabaseColumn {
  name: string
  dataType: string
  logicalType?: string
  columnType?: string
  nullable: boolean
  primaryKey: boolean
  autoIncrement?: boolean
  sequence?: string
  generated?: boolean
  binary?: boolean
  readOnly: boolean
}

export interface DatabaseQueryResult {
  columns: DatabaseColumn[]
  rows: unknown[][]
  rowCount: number
  truncated: boolean
  affectedRows: number
  lastInsertId: number
  elapsedMs: number
  statementType: string
  editable: boolean
  editableReason: string
  table: string
  database: string
  primaryKeys: string[]
}

export interface DatabaseChanges {
  database: string
  table: string
  updates: { keys: Record<string, unknown>; changes: Record<string, unknown> }[]
  inserts: Record<string, unknown>[]
  deletes: { keys: Record<string, unknown> }[]
}

export interface DatabaseStatementSet {
  updates: string[]
  inserts: string[]
  deletes: string[]
}

export interface DatabaseApplyResult {
  updated: number
  inserted: number
  deleted: number
  statements: DatabaseStatementSet
}

export interface DatabaseStatementOutcome {
  sql: string
  status: 'success' | 'error' | string
  statementType: string
  result?: DatabaseQueryResult
  error?: string
  elapsedMs: number
}

export interface DatabaseBatchResult {
  statements: DatabaseStatementOutcome[]
  total: number
  succeeded: number
  failed: number
  elapsedMs: number
  mode?: 'parallel' | 'sequential' | string
}

export const databaseApi = {
  list: () => get<DatabaseConnection[]>('/databases'),
  create: (data: Record<string, unknown>) => post<DatabaseConnection>('/databases', data),
  update: (id: number, data: Record<string, unknown>) => put<DatabaseConnection>(`/databases/${id}`, data),
  remove: (id: number) => del<{ deleted: boolean }>(`/databases/${id}`),
  test: (id: number) => post<{ version: string; elapsedMs: number }>(`/databases/${id}/test`),
  testConfig: (data: Record<string, unknown>) =>
    post<{ version: string; elapsedMs: number }>('/databases/test-connection', data),
  schemas: (id: number) => get<string[]>(`/databases/${id}/schemas`),
  tables: (id: number, database?: string) => get<string[]>(`/databases/${id}/tables`, { database }),
  columns: (id: number, database: string | undefined, table: string) =>
    get<DatabaseColumn[]>(`/databases/${id}/columns`, { database, table }),
  query: (id: number, data: { database?: string; sql: string; limit?: number; offset?: number }) =>
    post<DatabaseQueryResult>(`/databases/${id}/query`, data),
  queryBatch: (
    id: number,
    data: { database?: string; sql: string; limit?: number; mode?: 'parallel' | 'sequential' },
    config?: Record<string, unknown>,
  ) => post<DatabaseBatchResult>(`/databases/${id}/query/batch`, data, config),
  previewChanges: (id: number, data: DatabaseChanges) =>
    post<DatabaseStatementSet>(`/databases/${id}/changes/preview`, data),
  applyChanges: (id: number, data: DatabaseChanges) =>
    post<DatabaseApplyResult>(`/databases/${id}/changes/apply`, data),
}

export const userApi = {
  list: () => get<User[]>('/users'),
  create: (data: Record<string, unknown>) => post<User>('/users', data),
  update: (id: number, data: Record<string, unknown>) => put<User>(`/users/${id}`, data),
  remove: (id: number) => del<{ deleted: boolean }>(`/users/${id}`),
  resetOtp: (id: number) => post<{ reset: boolean }>(`/users/${id}/otp/reset`),
}

export const projectApi = {
  list: () => get<Project[]>('/projects'),
  get: (id: number) => get<Project>(`/projects/${id}`),
  create: (data: { name: string; description?: string; scriptId?: number; parentId?: number }) => post<Project>('/projects', data),
  update: (
    id: number,
    data: {
      name?: string
      description?: string
      scriptId?: number
      /** 0 表示移动到顶层 */
      parentId?: number
      directoryIds?: number[]
      memberIds?: number[]
      policy?: {
        backupBeforeDeploy?: boolean
        allowOverwrite?: boolean
        keepReleases?: number
      }
    },
  ) => put<Project>(`/projects/${id}`, data),
  remove: (id: number) => del<{ deleted: boolean }>(`/projects/${id}`),
  history: (id: number) => get<ProjectHistoryItem[]>(`/projects/${id}/history`),
  publish: (id: number, data: { packageId: number; preScriptId?: number; scriptId?: number; otp?: string }) =>
    post<PublishResult>(`/projects/${id}/publish`, data),
  rollback: (id: number, data: { batchNo: string; otp?: string }) =>
    post<PublishResult>(`/projects/${id}/rollback`, data),
}

export const overviewApi = {
  get: () => get<Overview>('/overview'),
}

// ---------- 浏览器终端与 SFTP 文件管理 ----------

/** SFTP 目录列表条目 */
export interface FileEntry {
  name: string
  size: number
  mode: string
  modTime: string
  isDir: boolean
}

/** 浏览器终端 WS 地址（token 走 query，浏览器 WS 无法自定义 Authorization 头） */
export function terminalWSUrl(serverId: number, otp?: string): string {
  const base = appBasePath()
  const proto = location.protocol === 'https:' ? 'wss' : 'ws'
  const token = localStorage.getItem('packrun_token') || ''
  const params = new URLSearchParams({ token })
  if (otp) params.set('otp', otp)
  return `${proto}://${location.host}${base}api/v1/servers/${serverId}/terminal/ws?${params.toString()}`
}

export const filesApi = {
  list: (serverId: number, path: string) =>
    get<{ path: string; entries: FileEntry[] }>(`/servers/${serverId}/files`, { path }),
  /** 在线编辑：读取文本文件内容（仅限上限内的 UTF-8 文本文件） */
  read: (serverId: number, path: string) =>
    get<{ path: string; content: string; size: number }>(`/servers/${serverId}/files/read`, { path }),
  /** 在线编辑：整文件覆盖保存 */
  write: (serverId: number, path: string, content: string, otp?: string) =>
    post<{ path: string; size: number }>(`/servers/${serverId}/files/write`, { path, content, otp }),
  /** blob 下载：axios 携带 Authorization，响应为二进制流 */
  download: async (serverId: number, path: string): Promise<Blob> => {
    const res = await http.get(`/servers/${serverId}/files/download`, {
      params: { path },
      responseType: 'blob',
      timeout: 10 * 60 * 1000,
    })
    return res as unknown as Blob
  },
  /** 上传：path 为目标文件的完整绝对路径；onProgress 上报已发送字节 */
  upload: (
    serverId: number,
    path: string,
    file: File,
    options?: { otp?: string; onProgress?: (loaded: number) => void },
  ) => {
    const form = new FormData()
    form.append('path', path)
    if (options?.otp) form.append('otp', options.otp)
    form.append('file', file)
    return http.post(`/servers/${serverId}/files/upload`, form, {
      headers: { 'Content-Type': 'multipart/form-data' },
      timeout: 15 * 60 * 1000,
      onUploadProgress: (e) => {
        if (e.total) options?.onProgress?.(e.loaded)
      },
    }) as unknown as Promise<{ path: string; size: number }>
  },
  mkdir: (serverId: number, path: string, otp?: string) =>
    post<{ path: string }>(`/servers/${serverId}/files/mkdir`, { path, otp }),
  rename: (serverId: number, from: string, to: string, otp?: string) =>
    post<{ path: string }>(`/servers/${serverId}/files/rename`, { from, to, otp }),
  remove: (serverId: number, path: string, recursive: boolean, otp?: string) =>
    post<{ deleted: boolean }>(`/servers/${serverId}/files/delete`, { path, recursive, otp }),
}
