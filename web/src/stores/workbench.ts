import { reactive, ref } from 'vue'
import { defineStore } from 'pinia'
import { ElMessage } from 'element-plus'
import { newUploadToken, packageApi, projectApi, type Package } from '@/api'

/** 工作台当前选中的发布包：本地待上传文件（携带稳定幂等令牌）或最近上传的已登记包 */
export type StagedSelection =
  | { mode: 'file'; file: File; token: string }
  | { mode: 'pkg'; pkg: Package }

export interface PublishResult {
  batchNo: string
  version: string
}

export interface UploadTaskState {
  /** 上传或发布请求是否在途 */
  active: boolean
  phase: '' | 'upload' | 'publish'
  pct: number
  retry: number
  /** 上传失败原因；成功后清空 */
  error: string
  /** 上传成功后缓存的包记录：发布失败重试时直接复用，不重复上传 */
  package: Package | null
}

export interface ProjectWorkState {
  staged: StagedSelection | null
  publishing: boolean
  upload: UploadTaskState
  publishError: string
  publishResult: PublishResult | null
  /** 发布成功次数，用于通知视图刷新历史批次 */
  publishSeq: number
}

export interface PublishOptions {
  preScriptId?: number
  scriptId?: number
  otp?: string
}

export interface PublishOutcome {
  ok: boolean
  result?: PublishResult
  error?: string
}

function emptyUpload(): UploadTaskState {
  return { active: false, phase: '', pct: 0, retry: 0, error: '', package: null }
}

function emptyState(): ProjectWorkState {
  return {
    staged: null,
    publishing: false,
    upload: emptyUpload(),
    publishError: '',
    publishResult: null,
    publishSeq: 0,
  }
}

function resetUpload(state: ProjectWorkState) {
  state.upload.active = false
  state.upload.phase = ''
  state.upload.pct = 0
  state.upload.retry = 0
  state.upload.error = ''
  state.upload.package = null
}

/**
 * 项目工作台上传/发布会话。
 *
 * 状态按项目 id 保存在 Pinia 中，不随 ProjectsView 路由卸载而销毁：
 * - 上传中切换页面/切换项目，上传请求继续执行，返回后按实时状态恢复进度；
 * - 上传完成后切换/发布失败重试，复用已登记的包记录，不会重复上传；
 * - 上传失败保留所选文件与稳定令牌，重试时服务端按令牌续传已完成分片。
 */
export const useWorkbenchStore = defineStore('workbench', () => {
  const selectedProjectId = ref<number | null>(null)
  const states = reactive<Record<number, ProjectWorkState>>({})
  // 同一项目同一时刻只允许一个上传/发布流程，重复触发复用同一个 Promise，避免重复上传
  const inflight = new Map<number, Promise<PublishOutcome>>()

  function stateOf(projectId: number): ProjectWorkState {
    if (!states[projectId]) states[projectId] = emptyState()
    return states[projectId]
  }

  function setSelectedProject(projectId: number | null) {
    selectedProjectId.value = projectId
    if (projectId !== null) stateOf(projectId)
  }

  function dropProject(projectId: number) {
    delete states[projectId]
    if (selectedProjectId.value === projectId) selectedProjectId.value = null
  }

  function reset() {
    selectedProjectId.value = null
    for (const key of Object.keys(states)) delete states[Number(key)]
    inflight.clear()
  }

  function stageFile(projectId: number, file: File): boolean {
    const state = stateOf(projectId)
    if (state.publishing) return false
    state.staged = { mode: 'file', file, token: newUploadToken() }
    resetUpload(state)
    state.publishError = ''
    state.publishResult = null
    return true
  }

  function stagePackage(projectId: number, pkg: Package): boolean {
    const state = stateOf(projectId)
    if (state.publishing) return false
    state.staged = { mode: 'pkg', pkg }
    resetUpload(state)
    state.publishError = ''
    state.publishResult = null
    return true
  }

  function clearStaged(projectId: number): boolean {
    const state = stateOf(projectId)
    if (state.publishing) return false
    state.staged = null
    resetUpload(state)
    state.publishError = ''
    return true
  }

  function clearPublishResult(projectId: number) {
    stateOf(projectId).publishResult = null
  }

  function clearFeedback(projectId: number) {
    const state = stateOf(projectId)
    state.publishError = ''
    state.publishResult = null
  }

  function setPublishError(projectId: number, message: string) {
    stateOf(projectId).publishError = message
  }

  async function runPublish(
    projectId: number,
    state: ProjectWorkState,
    staged: StagedSelection,
    options: PublishOptions,
  ): Promise<PublishOutcome> {
    state.publishing = true
    state.publishError = ''
    state.publishResult = null
    state.upload.active = true
    state.upload.error = ''
    state.upload.retry = 0
    try {
      let packageId: number
      if (staged.mode === 'file') {
        let pkg = state.upload.package
        if (!pkg) {
          state.upload.phase = 'upload'
          state.upload.pct = 0
          try {
            pkg = await packageApi.upload(staged.file, (pct) => {
              state.upload.pct = pct
            }, {
              projectId,
              token: staged.token,
              keepSessionOnError: true,
              onRetry: (attempt) => {
                state.upload.retry = attempt
              },
            })
          } catch (e: any) {
            const message = e?.message || '上传失败'
            state.upload.retry = 0
            state.upload.error = message
            state.upload.phase = ''
            state.publishError = message
            ElMessage.error(message)
            return { ok: false, error: message }
          }
          state.upload.retry = 0
          state.upload.pct = 100
          state.upload.package = pkg
        }
        packageId = pkg.id
      } else {
        packageId = staged.pkg.id
      }

      state.upload.phase = 'publish'
      state.upload.pct = 100
      try {
        const res = await projectApi.publish(projectId, {
          packageId,
          preScriptId: options.preScriptId ?? 0,
          scriptId: options.scriptId ?? 0,
          otp: options.otp || undefined,
        })
        const result: PublishResult = { batchNo: res.batchNo, version: res.version }
        state.publishResult = result
        state.publishSeq += 1
        state.staged = null
        resetUpload(state)
        ElMessage.success(`发布任务已受理：批次 ${res.batchNo}`)
        return { ok: true, result }
      } catch (e: any) {
        const message = e?.message || '发布失败'
        state.publishError = message
        ElMessage.error(message)
        return { ok: false, error: message }
      }
    } finally {
      state.publishing = false
      state.upload.active = false
      state.upload.phase = ''
      state.upload.retry = 0
    }
  }

  function publishProject(projectId: number, options: PublishOptions = {}): Promise<PublishOutcome> {
    const existing = inflight.get(projectId)
    if (existing) return existing
    const state = stateOf(projectId)
    if (!state.staged) return Promise.resolve({ ok: false, error: '请先拖入或点选发布包' })
    const task = runPublish(projectId, state, state.staged, options)
    inflight.set(projectId, task)
    void task.finally(() => {
      if (inflight.get(projectId) === task) inflight.delete(projectId)
    })
    return task
  }

  return {
    selectedProjectId,
    stateOf,
    setSelectedProject,
    dropProject,
    reset,
    stageFile,
    stagePackage,
    clearStaged,
    clearPublishResult,
    clearFeedback,
    setPublishError,
    publishProject,
  }
})
