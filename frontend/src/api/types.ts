export type UserRole = 'admin' | 'operator'
export type UserStatus = 'active' | 'disabled'

export type User = {
  id: string
  email: string
  role: UserRole
  status: UserStatus
  created_at: string
}

export type LoginResponse = {
  access_token: string
  token_type: 'Bearer'
  expires_in: number
  user: User
}

export type CreateUserInput = {
  email: string
  password: string
  role: UserRole
}

export type EntityResponse<T> = {
  data: T[]
}

export type Health = {
  status: string
  service: string
  version: string
}

export type Readiness = {
  status: string
}

export type Diagnostics = {
  status: 'ok' | 'degraded'
  service: {
    name: string
    version: string
    started_at: string
    uptime_seconds: number
  }
  runtime: {
    go_version: string
    goroutines: number
    heap_alloc_bytes: number
    heap_sys_bytes: number
    gc_cycles: number
  }
  http: {
    requests_total: number
    errors_total: number
    in_flight: number
  }
  database: {
    status: 'ok' | 'unavailable'
    ping_latency_ms: number
    open_connections: number
    in_use_connections: number
    idle_connections: number
    wait_count: number
    wait_duration_ms: number
  }
}

export type ApiToken = {
  id: string
  user_id: string
  name: string
  prefix: string
  status: 'active' | 'revoked'
  expires_at: string | null
  last_used_at: string | null
  created_at: string
  revoked_at?: string | null
  output_token_limit: number | null
  output_tokens_used: number
  output_tokens_reserved: number
  output_tokens_remaining: number | null
}

export type CreateApiTokenInput = {
  user_id: string
  name: string
  expires_at: string | null
  output_token_limit: number | null
}

export type CreatedApiToken = {
  token: string
  api_token: ApiToken
}

export type ProviderKind = 'openai' | 'anthropic' | 'gemini'

export type ProviderChannel = {
  id: string
  name: string
  provider: ProviderKind
  base_url: string
  status: 'active' | 'disabled'
  priority: number
  weight: number
  credential_configured: boolean
  created_at: string
  updated_at: string
}

export type CreateProviderChannelInput = {
  name: string
  provider: ProviderKind
  base_url: string
  credential: string
  status: ProviderChannel['status']
  priority: number
  weight: number
}

export type ProviderModel = {
  id: string
  object: string
  created: number
  owned_by: string
}

export type ProviderModelsResponse = {
  channel_id: string
  data: ProviderModel[]
}

export type UsageRecord = {
  id: string
  api_token_id: string
  user_id: string
  operation: 'chat_completions' | 'responses'
  provider: ProviderKind
  channel_id: string
  model: string
  usage: {
    input_tokens: number
    output_tokens: number
    total_tokens: number
  }
  settled_at: string
}

export type AuditOutcome = 'success' | 'denied' | 'rejected' | 'failure'

export type AuditEvent = {
  id: string
  request_id: string
  actor_user_id?: string
  api_token_id?: string
  action: string
  outcome: AuditOutcome
  subject_type?: string
  subject_id?: string
  source_ip: string
  http_status: number
  created_at: string
}

export type DashboardSnapshot = {
  health: Health
  ready: boolean
  diagnostics: Diagnostics
  users: User[]
  apiTokens: ApiToken[]
  channels: ProviderChannel[]
  usage: UsageRecord[]
  auditEvents: AuditEvent[]
  fetchedAt: Date
}
