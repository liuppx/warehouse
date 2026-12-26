<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { ElMessageBox } from 'element-plus'
import { integrationAuthorizationApi, type IntegrationAuthorization } from '@/api'

const grants = ref<IntegrationAuthorization[]>([])
const nextPage = ref<string | null>(null)
const busy = ref(false)
const error = ref('')
const labels = { active: '生效中', approved: '已批准', denied: '已拒绝', revoked: '已撤销', expired: '已过期', pending: '待确认' }

async function load(page?: string) {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    const result = await integrationAuthorizationApi.list(page)
    grants.value = page ? [...grants.value, ...result.items] : result.items
    nextPage.value = result.nextPageToken
  } catch {
    error.value = '无法读取应用授权，请刷新重试。'
  } finally {
    busy.value = false
  }
}

async function revoke(grant: IntegrationAuthorization) {
  try {
    await ElMessageBox.confirm(
      '撤销后，' + grant.clientName + ' 将立即失去本次授权的目录访问权限。已经导入的数据会保留。',
      '撤销应用授权', { confirmButtonText: '确认撤销', cancelButtonText: '取消', type: 'warning' }
    )
  } catch {
    return
  }
  busy.value = true
  error.value = ''
  try {
    const result = await integrationAuthorizationApi.revoke(grant.id)
    grant.status = result.status
  } catch {
    error.value = '未能确认撤销结果，请刷新后重试。'
  } finally {
    busy.value = false
  }
}

onMounted(() => load())
</script>

<template>
  <section v-loading="busy" aria-label="应用授权记录">
    <header>
      <span>查看各应用获准访问的目录和操作。撤销只影响对应的授权记录。</span>
      <el-button size="small" :disabled="busy" @click="load()">刷新</el-button>
    </header>
    <p v-if="error" role="alert">{{ error }}</p>
    <el-empty v-if="!grants.length && !busy && !error" description="暂无应用授权记录" />
    <article v-for="grant in grants" :key="grant.id">
      <div>
        <strong>{{ grant.clientName }}</strong> · {{ grant.clientId }}
        <el-tag size="small" :type="grant.status === 'active' ? 'success' : 'info'">{{ labels[grant.status] }}</el-tag>
        <div v-for="path in grant.pathPrefixes" :key="path"><code>{{ path }}</code></div>
        <small v-if="grant.pathPrefixes.length">
          {{ grant.scopes.map(scope => scope === 'asset:read' ? '读取' : '写入').join('、') }}
          · 到期时间 {{ new Date(grant.expiresAt).toLocaleString() }}
        </small>
        <small v-else>申请时间 {{ new Date(grant.createdAt).toLocaleString() }}</small>
      </div>
      <el-button v-if="['active', 'approved'].includes(grant.status)" type="danger" plain size="small"
        :disabled="busy" @click="revoke(grant)">撤销</el-button>
    </article>
    <el-button v-if="nextPage" text :disabled="busy" @click="load(nextPage)">加载更多</el-button>
  </section>
</template>

<style scoped>
header, article { display: flex; align-items: center; justify-content: space-between; gap: 16px; }
header, small { color: var(--el-text-color-regular); font-size: 13px; }
article { border-bottom: 1px solid var(--el-border-color-light); padding: 16px 0; line-height: 1.75; overflow-wrap: anywhere; }
small { display: block; }
.el-tag { margin-left: 6px; }
[role="alert"] { color: var(--el-color-danger); }
</style>
