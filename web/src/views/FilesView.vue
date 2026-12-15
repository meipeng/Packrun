<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Back, Delete, Download, Folder, FolderAdd, Refresh, Upload as UploadIcon } from '@element-plus/icons-vue'
import { filesApi, serverApi, type FileEntry, type Server } from '@/api'

const route = useRoute()
const router = useRouter()
const id = Number(route.params.id)

const server = ref<Server | null>(null)
const path = ref('/')
const entries = ref<FileEntry[]>([])
const loading = ref(false)

const uploadRef = ref()
const uploading = ref(false)
const uploadPct = ref(0)
const uploadName = ref('')

const otpInput = ref('')
const otpVisible = ref(false)
let pendingAction: ((otp: string) => Promise<void>) | null = null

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

async function load() {
  loading.value = true
  try {
    const data = await filesApi.list(id, path.value)
    path.value = data.path
    entries.value = sortEntries(data.entries || [])
  } catch (e: any) {
    ElMessage.error(e.message)
  } finally {
    loading.value = false
  }
}

function enter(item: FileEntry) {
  if (!item.isDir) return
  path.value = joinPath(path.value, item.name)
  load()
}

function joinPath(dir: string, name: string): string {
  if (dir === '/') return '/' + name
  return dir.replace(/\/+$/, '') + '/' + name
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
  pendingAction = (otp) => action(otp)
  otpInput.value = ''
  otpVisible.value = true
}

async function submitOTP() {
  if (otpInput.value.length !== 6) {
    ElMessage.warning('请输入 6 位动态口令')
    return
  }
  const action = pendingAction
  otpVisible.value = false
  if (action) {
    try {
      await action(otpInput.value)
    } catch (e: any) {
      ElMessage.error(e.message)
    }
    pendingAction = null
  }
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

async function onUploadChange(file: { raw?: File }) {
  const raw = file.raw
  if (!raw) return
  const target = joinPath(path.value, raw.name)
  uploading.value = true
  uploadPct.value = 0
  uploadName.value = raw.name
  try {
    await filesApi.upload(id, target, raw, {
      otp: undefined,
      onProgress: (loaded) => {
        uploadPct.value = Math.round((loaded / raw.size) * 100)
      },
    })
    ElMessage.success('上传完成')
    load()
  } catch (e: any) {
    if (e?.code === 1428) {
      // 生产环境写操作要求 OTP：收集口令后重试整个上传
      withOTP(async (otp) => {
        await filesApi.upload(id, target, raw, {
          otp,
          onProgress: (loaded) => {
            uploadPct.value = Math.round((loaded / raw.size) * 100)
          },
        })
        ElMessage.success('上传完成')
        load()
      })
    } else {
      ElMessage.error(e?.message || '上传失败')
    }
  } finally {
    uploading.value = false
    uploadPct.value = 0
    uploadName.value = ''
    uploadRef.value?.clearFiles()
  }
}

onMounted(async () => {
  try {
    server.value = await serverApi.get(id)
  } catch (e: any) {
    ElMessage.error(e.message)
    router.push('/servers')
    return
  }
  load()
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
        <el-button :icon="Refresh" circle title="刷新" @click="load" />
        <el-button :icon="FolderAdd" circle title="新建文件夹" @click="mkdir" />
        <el-upload
          ref="uploadRef"
          :show-file-list="false"
          :auto-upload="false"
          :on-change="onUploadChange"
          :disabled="uploading"
        >
          <el-button type="primary" :icon="UploadIcon" :loading="uploading">
            {{ uploading ? `上传 ${uploadPct}%` : '上传' }}
          </el-button>
        </el-upload>
      </div>
    </div>

    <el-progress
      v-if="uploading"
      :percentage="uploadPct"
      :stroke-width="6"
      class="upload-bar"
      :format="() => uploadName"
    />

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
        <el-table-column label="操作" width="200" class-name="nowrap-col">
          <template #default="{ row }">
            <el-button v-if="!row.isDir" link type="primary" :icon="Download" @click="download(row)">下载</el-button>
            <el-button link type="primary" @click="rename(row)">重命名</el-button>
            <el-button link type="danger" :icon="Delete" @click="remove(row)">删除</el-button>
          </template>
        </el-table-column>
      </el-table>
    </div>

    <el-dialog v-model="otpVisible" title="生产环境二次认证" width="360" :close-on-click-modal="false">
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

.files-table {
  padding: 6px 8px;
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
</style>
