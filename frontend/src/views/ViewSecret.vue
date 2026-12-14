<script setup lang="ts">
import { computed, onBeforeUnmount, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { receiveAttachment, type TransferCredentials } from '../lib/attachmentTransfer'
import { formatFileSize } from '../lib/formatFileSize'

const router = useRouter()
const route = useRoute()
const password = ref('')
const content = ref('')
const showContent = ref(false)
const error = ref('')
const loading = ref(false)
const copyMessage = ref('')
const attachmentStatus = ref('')
const attachment = ref<Pick<File, 'name' | 'size' | 'type'> | null>(null)
const attachmentState = ref<'connecting' | 'receiving' | 'ready' | 'error'>('connecting')
const attachmentURL = ref('')
const receivedFile = ref<File | null>(null)
const attachmentTitle = computed(() => ({
  connecting: '正在建立 WebRTC 连接',
  receiving: '正在接收附件',
  ready: '附件已就绪',
  error: 'WebRTC 未连接',
})[attachmentState.value])
let attachmentCredentials: TransferCredentials | undefined
let transferAttempt = 0
let stopReceivingAttachment: (() => void) | undefined

onBeforeUnmount(() => {
  transferAttempt += 1
  stopReceivingAttachment?.()
  if (attachmentURL.value) URL.revokeObjectURL(attachmentURL.value)
})

async function viewSecret() {
  if (!password.value.trim() || loading.value) return
  const key = route.params.key as string
  if (!key) {
    error.value = '无效的密钥链接'
    return
  }

  loading.value = true
  error.value = ''
  try {
    await consumeSecret(key)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '未知错误，请稍后重试'
  } finally {
    loading.value = false
  }
}

function connectAttachment() {
  if (!attachmentCredentials || !attachment.value || attachmentURL.value) return
  const attempt = ++transferAttempt
  stopReceivingAttachment?.()
  stopReceivingAttachment = undefined
  attachmentState.value = 'connecting'
  attachmentStatus.value = '正在等待发送方建立 WebRTC 点对点连接…'
  const isCurrent = () => attempt === transferAttempt && !attachmentURL.value
  try {
    stopReceivingAttachment = receiveAttachment(attachmentCredentials, {
      onStatus: (message) => {
        if (isCurrent()) attachmentStatus.value = message
      },
      onProgress: (transferred, total) => {
        if (!isCurrent()) return
        attachmentState.value = 'receiving'
        attachmentStatus.value = `正在接收附件：${Math.round(transferred / total * 100)}%`
      },
      onComplete: (file) => {
        if (!isCurrent()) return
        receivedFile.value = file
        attachmentURL.value = URL.createObjectURL(file)
        attachmentState.value = 'ready'
        attachmentStatus.value = '附件接收完成，请点击“下载文件”保存。'
      },
      onError: (message) => {
        if (!isCurrent()) return
        attachmentState.value = 'error'
        attachmentStatus.value = message
      },
    }, attachment.value)
  } catch {
    attachmentState.value = 'error'
    attachmentStatus.value = '无法启动 WebRTC 点对点连接，请检查浏览器支持与网络权限后重试。'
  }
}

async function consumeSecret(key: string) {
  // Submit the extraction code in the request body so it never appears in the
  // URL, browser history, or proxy access logs.
  const response = await fetch(`/api/secret/get?key=${encodeURIComponent(key)}`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: password.value }),
    })
  if (!response.ok) {
    // The backend deliberately does not distinguish a wrong extraction code
    // from a missing/expired secret, and returns 404 for both.
    if (response.status === 404) throw new Error('密钥不存在、已失效或提取码错误')
    // 429 = rate limit or too many failed attempts for this key.
    if (response.status === 429) throw new Error('尝试次数过多，请稍后再试')
    throw new Error('服务器错误，请稍后重试')
  }
  const data = await response.json()
  content.value = data.content
  attachment.value = data.attachment ?? null
  showContent.value = true
  if (attachment.value) {
    attachmentCredentials = { key, password: password.value }
    connectAttachment()
  }
}

async function copyContent() {
  try {
    await navigator.clipboard.writeText(content.value)
    copyMessage.value = '内容已复制'
    window.setTimeout(() => (copyMessage.value = ''), 2000)
  } catch {
    copyMessage.value = '复制失败，请手动复制'
  }
}

function retryInput() {
  error.value = ''
}

function goHome() {
  router.push('/')
}
</script>

<template>
  <div class="mx-auto flex w-full max-w-5xl items-center px-5 py-12 sm:px-7 sm:py-16 lg:px-8">
    <div class="w-full text-center">
      <template v-if="!showContent && !error">
        <div class="mb-4 inline-flex items-center gap-3 text-sm font-bold text-[var(--primary)]"><span class="h-2 w-2 rounded-full bg-[var(--primary)] shadow-[0_0_0_6px_rgba(37,99,235,.1)]"></span>一次性秘密</div>
        <h1 class="text-[clamp(2.5rem,6vw,4rem)] font-black leading-tight tracking-[-0.045em]">查看秘密内容</h1>
        <p class="mx-auto mt-4 max-w-2xl text-base text-[var(--muted)] sm:text-lg">输入提取码后，秘密将被读取并立即销毁</p>
        <div class="mx-auto my-7 flex max-w-xl items-center justify-center gap-3 text-xs text-[var(--muted)] sm:gap-6 sm:text-sm"><strong class="text-[var(--primary)]">① 验证提取码</strong><span>→</span><span>② 查看内容</span><span>→</span><span>③ 自动销毁</span></div>

        <form class="app-surface mx-auto max-w-2xl space-y-5 rounded-[24px] p-6 text-left sm:p-8" @submit.prevent="viewSecret">
          <div><label for="password" class="mb-2 block text-sm font-bold">提取码</label><input id="password" v-model="password" aria-label="提取码" type="text" autocomplete="one-time-code" spellcheck="false" placeholder="请输入提取码（区分大小写）" class="h-16 w-full rounded-2xl border border-[var(--line)] bg-[var(--surface-soft)] px-5 text-center font-mono text-2xl font-black tracking-[.3em] text-[var(--text)] outline-none transition placeholder:text-base placeholder:font-normal placeholder:tracking-normal focus:border-[var(--primary)] focus:ring-4 focus:ring-blue-500/10"></div>
          <div class="flex items-center gap-2 text-xs text-[var(--muted)]"><svg class="h-4 w-4 text-[var(--primary)]" viewBox="0 0 24 24" fill="none" aria-hidden="true"><path d="m12 3 8 3v5c0 5-3.4 8.4-8 10-4.6-1.6-8-5-8-10V6l8-3Z" stroke="currentColor" stroke-width="1.8"/></svg>提取码仅用于本次解密</div>
          <button type="submit" :disabled="!password.trim() || loading" class="flex h-14 w-full items-center justify-center gap-2 rounded-xl bg-gradient-to-b from-blue-500 to-blue-700 font-bold text-white shadow-lg shadow-blue-600/20 transition hover:-translate-y-0.5 disabled:cursor-not-allowed disabled:opacity-45 disabled:hover:translate-y-0"><svg v-if="loading" class="h-5 w-5 animate-spin" viewBox="0 0 24 24" fill="none"><circle cx="12" cy="12" r="9" stroke="currentColor" stroke-opacity=".3" stroke-width="3"/><path d="M21 12a9 9 0 0 0-9-9" stroke="currentColor" stroke-width="3" stroke-linecap="round"/></svg><span>{{ loading ? '正在解密…' : '解密并查看' }}</span></button>
          <div class="flex gap-3 rounded-xl border border-amber-400/50 bg-amber-500/10 p-4 text-sm text-[var(--warning)]"><span aria-hidden="true">⚠</span><div><strong class="block">打开前请确认</strong><span>成功读取后，此链接将永久失效</span></div></div>
        </form>
      </template>

      <template v-else-if="showContent">
        <div class="app-surface mx-auto max-w-3xl space-y-5 rounded-[24px] p-6 sm:p-9">
          <div class="mx-auto grid h-14 w-14 place-items-center rounded-full bg-emerald-500/10 text-2xl text-[var(--success)]">✓</div>
          <div><p class="text-sm font-bold text-[var(--success)]">解密成功</p><h1 class="mt-1 text-3xl font-black tracking-tight sm:text-4xl">秘密内容</h1><p class="mt-2 text-sm text-[var(--muted)]">内容已读取并从服务器永久销毁</p></div>
          <div class="border-t border-[var(--line)] pt-5 text-left"><div class="mb-2 flex items-center justify-between gap-3"><span class="text-sm font-bold text-[var(--primary)]">仅此一次</span><button class="rounded-lg bg-[var(--primary)] px-4 py-2 text-sm font-bold text-white" @click="copyContent">复制内容</button></div><div class="min-h-40 whitespace-pre-wrap break-words rounded-xl border border-[var(--line)] bg-[var(--surface-soft)] p-5 font-mono leading-8">{{ content }}</div></div>
          <section v-if="attachment" class="space-y-3 rounded-xl border border-[var(--line)] bg-[var(--surface-soft)] p-4 text-left">
            <div class="flex items-start justify-between gap-3">
              <div class="min-w-0"><h2 class="text-sm font-bold">附件</h2><p class="mt-1 break-all text-sm font-semibold">{{ receivedFile?.name ?? attachment.name }}</p></div>
              <span class="flex-none text-xs tabular-nums text-[var(--muted)]">{{ formatFileSize(receivedFile?.size ?? attachment.size) }}</span>
            </div>
            <div role="status" aria-live="polite" class="rounded-lg border p-3 text-sm" :class="attachmentState === 'error' ? 'border-amber-400/50 bg-amber-500/10 text-[var(--warning)]' : 'border-blue-300/60 bg-blue-500/10 text-[var(--primary)]'">
              <strong class="block">{{ attachmentTitle }}</strong><p class="mt-1">{{ attachmentStatus }}</p>
            </div>
            <p class="text-xs leading-5 text-[var(--muted)]">附件不会经由服务器中转或暂存。双方必须同时在线并保持页面打开，连接失败不影响上方文本内容。</p>
            <a v-if="attachmentURL && receivedFile" :href="attachmentURL" :download="receivedFile.name" class="inline-flex h-11 w-full items-center justify-center rounded-lg bg-[var(--primary)] px-4 text-sm font-bold text-white">下载文件</a>
            <button v-else-if="attachmentState === 'error'" type="button" class="h-11 w-full rounded-lg border border-[var(--line)] bg-[var(--surface)] text-sm font-bold text-[var(--primary)] hover:bg-[var(--primary-soft)]" @click="connectAttachment">重新尝试连接</button>
          </section>
          <div class="flex gap-3 rounded-xl border border-amber-400/50 bg-amber-500/10 p-4 text-left text-sm text-[var(--warning)]"><span aria-hidden="true">⚠</span><div><strong class="block">此秘密已销毁</strong><span>关闭页面后将无法再次查看，请妥善保存需要的信息</span></div></div>
          <button data-test="home-button" class="h-13 w-full rounded-xl border border-[var(--line)] bg-[var(--surface)] font-bold text-[var(--primary)] hover:bg-[var(--primary-soft)]" @click="goHome">返回首页</button>
        </div>
      </template>

      <template v-else>
        <div class="app-surface mx-auto max-w-xl space-y-5 rounded-[24px] p-6 sm:p-9">
          <div class="mx-auto grid h-14 w-14 place-items-center rounded-full bg-red-500/10 text-2xl font-bold text-[var(--danger)]">!</div>
          <div><p class="text-sm font-bold text-[var(--muted)]">无法读取</p><h1 class="mt-1 text-3xl font-black tracking-tight sm:text-4xl">这个秘密已不存在</h1><p class="mt-2 text-sm text-[var(--muted)]">链接可能已被查看、过期，或输入有误</p></div>
          <div role="alert" class="rounded-xl border border-red-400/40 bg-red-500/10 p-4 text-left text-sm text-[var(--danger)]"><strong class="block">无法完成提取</strong>{{ error }}</div>
          <div class="space-y-3 rounded-xl border border-[var(--line)] bg-[var(--surface-soft)] p-4 text-left text-sm text-[var(--muted)]"><p>✓ 若只是提取码输入有误，秘密尚未销毁，可重新输入</p><p>✓ 内容已被他人读取并销毁，或分享链接已过期</p><p>✓ 短时间内尝试次数过多，请稍后再试</p></div>
          <div class="space-y-3">
            <button type="button" data-test="retry-button" class="h-13 w-full rounded-xl bg-[var(--primary)] font-bold text-white" @click="retryInput">重新输入提取码</button>
            <button type="button" data-test="home-button" class="h-13 w-full rounded-xl border border-[var(--line)] bg-[var(--surface)] font-bold text-[var(--primary)] hover:bg-[var(--primary-soft)]" @click="goHome">返回首页</button>
          </div>
          <p class="text-xs text-[var(--muted)]">一次性秘密仅在验证成功读取后销毁</p>
        </div>
      </template>
    </div>

    <Transition name="toast"><div v-if="copyMessage" role="status" class="fixed bottom-6 left-1/2 z-50 -translate-x-1/2 rounded-xl bg-slate-950 px-4 py-2.5 text-sm font-semibold text-white shadow-xl">{{ copyMessage }}</div></Transition>
  </div>
</template>

<style scoped>
.h-13 { height: 3.25rem; }
.toast-enter-active, .toast-leave-active { transition: opacity .2s, transform .2s; }
.toast-enter-from, .toast-leave-to { opacity: 0; transform: translate(-50%, .5rem); }
</style>
