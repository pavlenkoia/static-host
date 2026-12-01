<script setup lang="ts">
import { onBeforeUnmount, ref, watch } from 'vue'
import UiDialog from './ui/UiDialog.vue'
import UiButton from './ui/UiButton.vue'
import UiField from './ui/UiField.vue'
import UiInput from './ui/UiInput.vue'
import UiNotice from './ui/UiNotice.vue'
import UiSkeleton from './ui/UiSkeleton.vue'

type Settings = { enabled:boolean; host:string; port:number; username:string; password_set:boolean; subject_template:string; body_template:string }
const props = defineProps<{ open:boolean; api:(path:string, method?:string, body?:unknown)=>Promise<any>; sessionGeneration:number; secretGeneration:number }>()
const emit = defineEmits<{ close:[] }>()
const defaultSubject = 'Новая заявка — {{form_title}}'
const defaultBody = 'Сайт: {{site_url}}\nФорма: {{form_title}}\n\n{{fields}}'
const httpsRequired = 'Для ввода пароля откройте кабинет по HTTPS'
const { protocol, hostname } = window.location
const canEnterPassword = protocol === 'https:' || (protocol === 'http:' && (hostname === '[::1]' || /^127(?:\.\d+){3}$/.test(hostname)))
const settings = ref<Settings | null>(null)
const password = ref(''), error = ref(''), success = ref('')
const loading = ref(false), busy = ref(false)
const checking = ref(false), checkResult = ref<{ ok:boolean; message:string } | null>(null)
let requestGeneration = 0

watch(() => props.open, open => {
  requestGeneration++
  password.value = ''
  settings.value = null
  error.value = ''
  success.value = ''
  loading.value = false
  busy.value = false
  checking.value = false
  checkResult.value = null
  if (open) void load()
}, { flush:'sync' })
watch(() => props.sessionGeneration, () => { requestGeneration++; password.value = '' }, { flush:'sync' })
watch(() => props.secretGeneration, () => { password.value = '' }, { flush:'sync' })
onBeforeUnmount(() => { requestGeneration++; password.value = '' })

async function load() {
  const current = ++requestGeneration
  loading.value = true
  error.value = ''
  try {
    const result = await props.api('/api/forms-mail')
    if (current === requestGeneration && props.open) settings.value = result
  } catch {
    if (current === requestGeneration && props.open) error.value = 'Не удалось загрузить настройки почты.'
  } finally {
    if (current === requestGeneration) loading.value = false
  }
}
async function save() {
  if (!settings.value || busy.value || checking.value) return
  const current = requestGeneration
  const { enabled, host, port, username, subject_template, body_template } = settings.value
  const input = { enabled, host, port:Number(port), username, subject_template, body_template, ...(canEnterPassword && password.value ? { password:password.value } : {}) }
  busy.value = true
  error.value = ''
  success.value = ''
  checkResult.value = null
  try {
    const result = await props.api('/api/forms-mail', 'PUT', input)
    if (current === requestGeneration && props.open) {
      settings.value = result
      success.value = 'Настройки почты сохранены'
    }
  } catch (cause) {
    if (current === requestGeneration && props.open) {
      const code = (cause as {code?:string} | null)?.code
      const messages:Record<string,string> = {
        invalid_mail_settings:'Проверьте настройки SMTP-сервера и ящика отправителя.',
        invalid_mail_template:'Проверьте тему и текст шаблона письма.',
        smtp_password_required:'Введите пароль приложения для новых настроек SMTP.',
        https_required:httpsRequired,
      }
      error.value = (code && messages[code]) || 'Не удалось сохранить настройки почты.'
    }
  } finally {
    if (current === requestGeneration) { password.value = ''; busy.value = false }
  }
}
async function checkSMTP() {
  if (!settings.value?.password_set || busy.value || checking.value) return
  const current = requestGeneration
  checking.value = true
  checkResult.value = null
  try {
    await props.api('/api/forms-mail/check', 'POST')
    if (current === requestGeneration && props.open) {
      checkResult.value = { ok:true, message:'Подключение и вход в SMTP проверены. Письмо не отправлялось.' }
    }
  } catch (cause) {
    if (current === requestGeneration && props.open) {
      const code = (cause as {code?:string} | null)?.code
      const messages:Record<string,string> = {
        smtp_not_configured:'Сначала сохраните настройки SMTP и пароль приложения.',
        smtp_connect_failed:'Не удалось подключиться к SMTP. Проверьте хост, порт и доступность сервера.',
        smtp_starttls_failed:'Не удалось установить STARTTLS. Проверьте поддержку STARTTLS и сертификат сервера.',
        smtp_auth_failed:'SMTP не принял вход. Проверьте ящик отправителя и пароль приложения.',
      }
      checkResult.value = { ok:false, message:(code && messages[code]) || 'Не удалось проверить SMTP.' }
    }
  } finally {
    if (current === requestGeneration) checking.value = false
  }
}
function resetTemplate() {
  if (settings.value) { settings.value.subject_template = defaultSubject; settings.value.body_template = defaultBody }
}
</script>

<template>
  <UiDialog :open="open" title="Почта для форм" :busy="busy" @close="emit('close')">
    <div v-if="loading" class="grid gap-4" aria-busy="true"><span class="sr-only">Загрузка настроек почты</span><UiSkeleton/><UiSkeleton shape="block"/></div>
    <UiNotice v-if="error" tone="error">{{ error }}<template v-if="!settings" #action><UiButton @click="load">Повторить</UiButton></template></UiNotice>
    <UiNotice v-if="success" tone="success">{{ success }}</UiNotice>
    <form v-if="settings" id="forms-mail-form" @submit.prevent="save">
      <fieldset :disabled="busy" class="grid min-w-0 gap-4">
        <label class="flex items-center gap-2 font-semibold"><input v-model="settings.enabled" type="checkbox"> Включить отправку</label>
        <UiField v-slot="field" id="mail-host" label="SMTP-хост" hint="Для Mailcow используется STARTTLS, обычно порт 587."><UiInput :id="field.id" v-model="settings.host" :aria-describedby="field.describedBy" autocomplete="off" /></UiField>
        <UiField v-slot="field" id="mail-port" label="Порт"><UiInput :id="field.id" v-model="settings.port" type="number" min="1" max="65535" required /></UiField>
        <UiField v-slot="field" id="mail-username" label="Ящик отправителя"><UiInput :id="field.id" v-model="settings.username" autocomplete="off" /></UiField>
        <UiField v-slot="field" id="mail-password" label="Пароль приложения" :hint="!canEnterPassword ? httpsRequired : settings.password_set ? 'Пароль сохранён; оставьте поле пустым, чтобы сохранить его. Пароль никогда не показывается.' : 'Пароль никогда не показывается.'"><UiInput :id="field.id" v-model="password" type="password" :disabled="!canEnterPassword" :aria-describedby="field.describedBy" autocomplete="new-password" /></UiField>
        <div class="grid gap-2">
          <div><UiButton type="button" :disabled="!settings.password_set" :loading="checking" aria-describedby="mail-check-hint" @click="checkSMTP">Проверить SMTP</UiButton></div>
          <p id="mail-check-hint" class="text-sm text-muted">Используются сохранённые настройки. Письмо не отправляется.</p>
          <UiNotice v-if="checkResult" :tone="checkResult.ok ? 'success' : 'error'">{{ checkResult.message }}</UiNotice>
        </div>
        <UiField v-slot="field" id="mail-subject" label="Тема письма" hint="Подстановки: {{form_title}}, {{site_url}}."><UiInput :id="field.id" v-model="settings.subject_template" :aria-describedby="field.describedBy" required /></UiField>
        <UiField v-slot="field" id="mail-body" label="Текст письма" hint="Подстановки: {{form_title}}, {{site_url}}, {{fields}} (ровно один раз)."><textarea :id="field.id" v-model="settings.body_template" :aria-describedby="field.describedBy" required rows="7" class="min-h-11 w-full rounded-control border border-border bg-surface px-3 py-[9px] text-base leading-6 text-text transition-colors duration-120 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent disabled:bg-neutral-soft motion-reduce:transition-none"></textarea></UiField>
        <div><UiButton type="button" @click="resetTemplate">Шаблон по умолчанию</UiButton></div>
      </fieldset>
    </form>
    <template #footer><UiButton :disabled="busy" @click="emit('close')">Закрыть</UiButton><UiButton type="submit" form="forms-mail-form" variant="primary" :disabled="!settings || loading || checking" :loading="busy">Сохранить</UiButton></template>
  </UiDialog>
</template>
