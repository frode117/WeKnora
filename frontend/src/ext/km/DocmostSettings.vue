<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'

const props = defineProps<{ settings: Record<string, any> | undefined }>()
const emit = defineEmits<{ (e: 'update:settings', value: Record<string, any>): void }>()
const { t } = useI18n()

function patch(key: string, value: unknown) {
  emit('update:settings', { ...props.settings, [key]: value })
}

// folder_mode only changes the suggested file name, so rows created before the
// control existed report the connector default instead of being rewritten.
const folderMode = computed({
  get: () => props.settings?.folder_mode || 'none',
  set: (v: string) => patch('folder_mode', v),
})
// "markdown" asks Docmost to render the body (no export permission needed);
// "export" writes an export audit entry per page; "local" converts JSON locally.
const parseMode = computed({
  get: () => props.settings?.parse_mode || 'markdown',
  set: (v: string) => patch('parse_mode', v),
})
const includeArchived = computed({
  get: () => props.settings?.include_archived === true,
  set: (v: boolean) => patch('include_archived', v),
})
// Images sync by default; only an explicit false turns them off.
const inlineImages = computed({
  get: () => props.settings?.inline_images !== false,
  set: (v: boolean) => patch('inline_images', v),
})
</script>

<template>
  <section class="setting-drawer__section">
    <div class="form-item">
      <label class="form-label">{{ t('datasource.docmost.parseMode') }}</label>
      <t-select v-model="parseMode" :clearable="false">
        <t-option value="markdown" :label="t('datasource.docmost.parseModeMarkdown')" />
        <t-option value="export" :label="t('datasource.docmost.parseModeExport')" />
        <t-option value="local" :label="t('datasource.docmost.parseModeLocal')" />
      </t-select>
      <p class="form-desc">{{ t('datasource.docmost.parseModeHint') }}</p>
    </div>
    <div class="form-item">
      <label class="form-label">{{ t('datasource.docmost.folderMode') }}</label>
      <t-select v-model="folderMode" :clearable="false">
        <t-option value="none" :label="t('datasource.docmost.folderModeNone')" />
        <t-option value="space" :label="t('datasource.docmost.folderModeSpace')" />
        <t-option value="tree" :label="t('datasource.docmost.folderModeTree')" />
      </t-select>
      <p class="form-desc">{{ t('datasource.docmost.folderModeHint') }}</p>
    </div>
    <div class="form-item">
      <label class="form-label">{{ t('datasource.docmost.includeArchived') }}</label>
      <t-switch v-model="includeArchived" />
      <p class="form-desc">{{ t('datasource.docmost.includeArchivedHint') }}</p>
    </div>
    <div class="form-item">
      <label class="form-label">{{ t('datasource.docmost.inlineImages') }}</label>
      <t-switch v-model="inlineImages" />
      <p class="form-desc">{{ t('datasource.docmost.inlineImagesHint') }}</p>
    </div>
  </section>
</template>
