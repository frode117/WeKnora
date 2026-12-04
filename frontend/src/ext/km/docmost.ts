// Docmost data source definition, kept outside DataSourceEditorDialog.vue so the
// upstream dialog only needs a few reference lines (docs/ext/upstream-touchpoints.md).

// Password auth (email + password) is the only login the Community edition
// exposes; api_key is accepted for a deployment that already has one.
export const docmostConnectorDef = {
  type: 'docmost',
  available: true,
  docUrl: 'https://docmost.com/docs/',
  permissionDocUrl: '',
  permissionPageUrl: '',
  requiredPermissions: [],
  fields: [
    { key: 'base_url', labelKey: 'datasource.docmost.baseUrl', placeholder: 'https://docmost.example.com', hintKey: 'datasource.docmost.baseUrlHint' },
    { key: 'email', labelKey: 'datasource.docmost.email', placeholder: 'sync-bot@example.com', optional: true, hintKey: 'datasource.docmost.emailHint' },
    { key: 'password', labelKey: 'datasource.docmost.password', placeholder: '', secret: true, optional: true },
    { key: 'api_key', labelKey: 'datasource.docmost.apiKey', placeholder: '', secret: true, optional: true, hintKey: 'datasource.docmost.apiKeyHint' },
  ],
}

// An API key or a complete email/password pair is required.
export function docmostCredentialsValid(credentials: Record<string, any>): boolean {
  const hasApiKey = String(credentials?.api_key || '').trim() !== ''
  const hasPassword = String(credentials?.email || '').trim() !== '' &&
    String(credentials?.password || '').trim() !== ''
  return hasApiKey || hasPassword
}
