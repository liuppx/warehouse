<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { getAccessToken } from '@yeying-community/web3-bs'
import { assetsApi, integrationAuthorizationApi, type AssetSpaceInfo, type IntegrationAuthorizationRequest } from '@/api'
import { getCurrentAccount, loginWithWallet } from '@/plugins/auth'

const route = useRoute()
const router = useRouter()
const request = ref<IntegrationAuthorizationRequest | null>(null)
const loading = ref(true)
const submitting = ref(false)
const loginRequired = ref(!getAccessToken())
const currentPath = ref('')
const browsing = ref(false)
const browseError = ref('')
let browseGeneration = 0
const directories = ref<string[]>([])
const spaces = ref<AssetSpaceInfo[]>([])
const paths = ref<string[]>([])
const scopes = ref<string[]>([])
const maxDuration = computed(() => {
  if (!request.value) return 86400
  // The request expires 10 minutes after creation. Both timestamps use the server clock.
  const seconds = (Date.parse(request.value.maxExpiresAt) - Date.parse(request.value.expiresAt)) / 1000 + 600
  return seconds > 604800 ? 2592000 : seconds > 86400 ? 604800 : 86400
})
const duration = ref(86400)
const error = ref('')
const walletAddress = ref(getCurrentAccount() || '')
type DecisionAttempt =
  | { action: 'approve'; key: string; payload: { scopes: string[]; pathPrefixes: string[]; expiresAt: string } }
  | { action: 'deny'; key: string }
const attemptedDecision = ref<DecisionAttempt | null>(null)

function attemptStorageKey(): string {
  return `warehouse-integration-decision:${requestId.value}`
}

function saveAttempt(attempt: DecisionAttempt): void {
  attemptedDecision.value = attempt
  sessionStorage.setItem(attemptStorageKey(), JSON.stringify(attempt))
}

function restoreAttempt(): void {
  if (!requestId.value) return
  try {
    const raw = sessionStorage.getItem(attemptStorageKey())
    if (!raw) return
    const attempt = JSON.parse(raw) as DecisionAttempt
    if ((attempt.action === 'approve' || attempt.action === 'deny') && typeof attempt.key === 'string') attemptedDecision.value = attempt
  } catch {
    sessionStorage.removeItem(attemptStorageKey())
  }
}

function clearAttempt(): void {
  attemptedDecision.value = null
  sessionStorage.removeItem(attemptStorageKey())
}

const requestId = computed(() => String(route.query.requestid || ''))
const expiresAt = computed(() => {
  const max = Date.parse(request.value?.maxExpiresAt || '')
  const selected = Date.now() + duration.value * 1000
  return new Date(Math.min(max || selected, selected)).toISOString()
})
const canApprove = computed(() => Boolean(request.value && paths.value.length && scopes.value.length && !submitting.value))
const currentSpaceRoot = computed(() => spaces.value.find(
  space => currentPath.value === space.path || currentPath.value.startsWith(space.path + '/')
)?.path)
const canAddDirectory = computed(() => Boolean(
  currentSpaceRoot.value && currentPath.value !== currentSpaceRoot.value && !browsing.value &&
  !browseError.value && !attemptedDecision.value && paths.value.length < 20 &&
  !paths.value.some(path => path === currentPath.value || currentPath.value.startsWith(path + '/') || path.startsWith(currentPath.value + '/'))
))

async function loadRequest(): Promise<void> {
  if (!requestId.value) {
    error.value = '授权链接缺少请求标识，请回到接入应用重新发起授权。'
    loading.value = false
    return
  }
  if (loginRequired.value) {
    loading.value = false
    return
  }
  try {
    request.value = await integrationAuthorizationApi.getRequest(requestId.value)
    if (request.value.status !== 'pending') {
      if (!attemptedDecision.value) error.value = request.value.status === 'expired' ? '授权请求已过期。' : '此请求已处理。'
      return
    }
    scopes.value = request.value.scopes.filter(scope => scope === 'asset:read')
    if (attemptedDecision.value?.action === 'approve') {
      scopes.value = [...attemptedDecision.value.payload.scopes]
      paths.value = [...attemptedDecision.value.payload.pathPrefixes]
    }
    duration.value = maxDuration.value
    await loadSpaces()
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : '无法读取授权请求。'
  } finally {
    loading.value = false
  }
}

async function loadSpaces(): Promise<void> {
  browseError.value = ''
  try {
    const available = await assetsApi.getSpaces()
    spaces.value = available.spaces.filter(space => ['/personal', '/apps', '/services'].includes(space.path))
    const initial = spaces.value.find(space => space.key === available.defaultSpace) ?? spaces.value[0]
    if (!initial) {
      browseError.value = '当前账号没有可选的资产空间。'
      return
    }
    await loadDirectories(initial.path)
  } catch {
    browseError.value = '无法加载资产空间，请重试。'
  }
}

async function loadDirectories(path: string): Promise<void> {
  const generation = ++browseGeneration
  currentPath.value = path.replace(/\/$/, '')
  directories.value = []
  browseError.value = ''
  browsing.value = true
  try {
    const result = await integrationAuthorizationApi.listDirectories(currentPath.value)
    if (generation === browseGeneration) directories.value = result.prefixes || []
  } catch {
    if (generation === browseGeneration) browseError.value = '无法读取此目录，请重试或选择其他目录。'
  } finally {
    if (generation === browseGeneration) browsing.value = false
  }
}

function addCurrentPath(): void {
  if (canAddDirectory.value) paths.value.push(currentPath.value)
}

function removePath(value: string): void {
  paths.value = paths.value.filter((item) => item !== value)
}

async function approve(): Promise<void> {
  if (!request.value || !canApprove.value || attemptedDecision.value?.action === 'deny') return
  if (!attemptedDecision.value) {
    saveAttempt({
      action: 'approve',
      key: crypto.randomUUID(),
      payload: { scopes: [...scopes.value], pathPrefixes: [...paths.value], expiresAt: expiresAt.value }
    })
  }
  await retryDecision()
}

async function retryDecision(): Promise<void> {
  if (!request.value || !attemptedDecision.value || submitting.value) return
  submitting.value = true
  error.value = ''
  try {
    const result = attemptedDecision.value.action === 'approve'
      ? await integrationAuthorizationApi.approve(request.value.id, attemptedDecision.value.payload, attemptedDecision.value.key)
      : await integrationAuthorizationApi.deny(request.value.id, attemptedDecision.value.key)
    window.location.replace(result.redirectUrl)
    clearAttempt()
  } catch (cause) {
    if (cause instanceof Error) {
      try {
        const { code } = JSON.parse(cause.message)
        if (['FORBIDDEN', 'INVALID_ARGUMENT', 'NOT_FOUND'].includes(code)) {
          clearAttempt()
          error.value = '请确认所选目录存在且你拥有相应权限，调整目录或操作后重新提交。'
          return
        }
      } catch { /* Keep the original idempotency key on an uncertain result. */ }
    }
    error.value = '未能确认授权结果，请重试。'
  } finally {
    submitting.value = false
  }
}

async function deny(): Promise<void> {
  if (!request.value || submitting.value || attemptedDecision.value?.action === 'approve') return
  if (!attemptedDecision.value) {
    saveAttempt({ action: 'deny', key: crypto.randomUUID() })
  }
  await retryDecision()
}

async function login(): Promise<void> {
  try {
    await loginWithWallet()
    walletAddress.value = getCurrentAccount() || ''
    loginRequired.value = false
    error.value = ''
    loading.value = true
    await loadRequest()
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : 'Warehouse 登录失败。'
  }
}

function goUp(): void {
  if (!currentSpaceRoot.value || currentPath.value === currentSpaceRoot.value) return
  void loadDirectories(currentPath.value.slice(0, currentPath.value.lastIndexOf('/')))
}

onMounted(() => {
  let policy = document.querySelector<HTMLMetaElement>('meta[name="referrer"]')
  if (!policy) {
    policy = document.createElement('meta')
    policy.name = 'referrer'
    document.head.append(policy)
  }
  policy.content = 'no-referrer'
  restoreAttempt()
  void loadRequest()
})
</script>

<template>
  <main class="authorization-page">
    <section class="authorization-card">
      <p class="eyebrow">WAREHOUSE ACCESS</p>
      <h1>授权目录访问</h1>
      <div v-if="loading" class="state-message">正在读取授权请求…</div>
      <div v-else-if="loginRequired" class="login-panel">
        <p>请先登录 Warehouse，再查看目录和确认授权。</p>
        <el-button type="primary" @click="login">使用钱包登录</el-button>
      </div>
      <template v-else-if="request">
        <div class="application-summary">
          <strong>{{ request.clientName }} · {{ request.clientId }}</strong>
          <span>申请访问你在 Warehouse 中选择的资产目录</span>
          <small>确认后返回 {{ request.callbackOrigin }}</small>
          <small v-if="walletAddress">当前授权钱包：{{ walletAddress }}</small>
          <small>请求将在 {{ new Date(request.expiresAt).toLocaleString() }} 过期</small>
        </div>
        <template v-if="request.status === 'pending'">
          <section class="form-section">
            <h2>允许的操作</h2>
            <el-checkbox-group v-model="scopes" :disabled="Boolean(attemptedDecision)">
              <el-checkbox v-for="scope in request.scopes" :key="scope" :value="scope">
                {{ scope === 'asset:read' ? '读取目录和文件' : '向目录写入文件' }}
              </el-checkbox>
            </el-checkbox-group>
          </section>
          <section class="form-section">
            <h2>选择可访问目录</h2>
            <p class="expiry-note">选择具体目录后点击「允许当前目录」。最多选择 20 个互不包含的目录，所选操作适用于全部目录及其内容。</p>
            <div v-if="spaces.length" class="space-list" role="group" aria-label="资产空间">
              <button v-for="space in spaces" :key="space.key" type="button"
                :disabled="Boolean(attemptedDecision)" :class="{ active: currentSpaceRoot === space.path }"
                :aria-pressed="currentSpaceRoot === space.path" @click="loadDirectories(space.path)">
                {{ space.name }}
              </button>
            </div>
            <div v-if="currentPath" class="path-bar">
              <span :title="currentPath">{{ currentPath }}</span>
              <el-button text :disabled="Boolean(attemptedDecision) || currentPath === currentSpaceRoot" @click="goUp">上一级</el-button>
              <el-button text type="primary" :disabled="!canAddDirectory" @click="addCurrentPath">允许当前目录</el-button>
            </div>
            <p v-if="browseError" class="error-message" role="alert">
              {{ browseError }}
              <el-button text @click="currentPath ? loadDirectories(currentPath) : loadSpaces()">重试</el-button>
            </p>
            <ul v-else class="directory-list">
              <li v-if="browsing" class="empty">正在加载目录…</li>
              <li v-else-if="!directories.length" class="empty">此目录没有下级目录</li>
              <li v-for="directory in directories" :key="directory">
                <button type="button" :disabled="Boolean(attemptedDecision)" @click="loadDirectories(directory)">
                  📁 {{ directory.split('/').filter(Boolean).at(-1) }}
                </button>
              </li>
            </ul>
            <div v-if="paths.length" class="selected-paths">
              <span v-for="path in paths" :key="path" class="path-chip">{{ path }} <button type="button" :disabled="Boolean(attemptedDecision)" @click="removePath(path)" aria-label="移除目录">×</button></span>
            </div>
          </section>
          <section class="form-section">
            <h2>授权有效期</h2>
            <el-select v-model="duration" :disabled="Boolean(attemptedDecision)" aria-label="授权有效期">
              <el-option :value="86400" label="1 天" />
              <el-option v-if="maxDuration >= 604800" :value="604800" label="7 天" />
              <el-option v-if="maxDuration >= 2592000" :value="2592000" label="30 天" />
            </el-select>
            <p class="expiry-note">最长可授权至 {{ new Date(request.maxExpiresAt).toLocaleString() }}</p>
          </section>
          <div class="actions"><el-button :disabled="submitting || attemptedDecision?.action === 'approve'" @click="deny">{{ attemptedDecision?.action === 'deny' ? '重试拒绝' : '拒绝' }}</el-button><el-button type="primary" :loading="submitting" :disabled="!canApprove || attemptedDecision?.action === 'deny'" @click="approve">{{ attemptedDecision?.action === 'approve' ? '重试确认' : '确认授权' }}</el-button></div>
        </template>
        <div v-else-if="attemptedDecision" class="login-panel">
          <p>Warehouse 已处理此授权请求。可以用原请求恢复回调地址，再返回接入应用。</p>
          <el-button type="primary" :loading="submitting" @click="retryDecision">返回 {{ request.clientName }}</el-button>
        </div>
      </template>
      <p v-if="error" class="error-message" role="alert">{{ error }}</p>
      <el-button v-if="error && request?.status !== 'pending'" text @click="router.push('/')">返回 Warehouse</el-button>
    </section>
  </main>
</template>

<style scoped>
.space-list { display: flex; flex-wrap: wrap; gap: 8px; margin: 12px 0; }
.space-list button { padding: 8px 12px; border: 1px solid #dce4e7; border-radius: 18px; background: #fff; color: #40505a; cursor: pointer; }
.space-list button.active { border-color: #32795f; background: #eaf4ef; color: #24634a; }
.application-summary, .path-chip { overflow-wrap: anywhere; }
.authorization-card .directory-list { max-height: 220px; overflow-y: auto; }

.authorization-page{min-height:100vh;display:grid;place-items:center;padding:32px 18px;background:#f3f6f8;color:#14202a}.authorization-card{width:min(100%,680px);padding:36px;border:1px solid #e3e9ed;border-radius:18px;background:white;box-shadow:0 18px 60px #18324412}.eyebrow{margin:0;color:#32795f;font-size:12px;font-weight:700;letter-spacing:.12em}.authorization-card h1{margin:10px 0 24px;font-size:28px}.application-summary{display:grid;gap:8px;padding:18px;border-radius:12px;background:#f5f8f7}.application-summary strong{font-size:17px}.application-summary span,.application-summary small,.expiry-note{color:#687781}.form-section{margin-top:24px}.form-section h2{margin:0 0 12px;font-size:16px}.path-bar{display:flex;align-items:center;gap:8px;padding:8px 10px;border:1px solid #dce4e7;border-radius:8px}.path-bar span{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-family:monospace}.directory-list{margin:8px 0;padding:4px 8px;border:1px solid #edf0f2;border-radius:8px;list-style:none}.directory-list button{width:100%;padding:10px;border:0;background:white;text-align:left;cursor:pointer}.directory-list button:hover{background:#f4f8f6}.empty{padding:12px;color:#87939a}.selected-paths{display:flex;flex-wrap:wrap;gap:8px;margin-top:10px}.path-chip{padding:6px 10px;border-radius:20px;background:#eaf4ef;font-size:12px}.path-chip button{margin-left:6px;border:0;background:transparent;cursor:pointer}.expiry-note{font-size:13px}.actions{display:flex;justify-content:flex-end;gap:8px;margin-top:28px}.error-message{margin-top:18px;color:#bd3f3f}.login-panel,.state-message{padding:20px 0}.login-panel p{margin:0 0 16px;color:#586771}@media(max-width:560px){.authorization-card{padding:24px 18px}.path-bar{flex-wrap:wrap}.path-bar span{flex-basis:100%}}
</style>
