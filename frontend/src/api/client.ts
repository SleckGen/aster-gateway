import type {
  ApiToken,
  AuditEvent,
  CreateApiTokenInput,
  CreateProviderChannelInput,
  CreatedApiToken,
  CreateUserInput,
  DashboardSnapshot,
  Diagnostics,
  EntityResponse,
  Health,
  LoginResponse,
  ProviderChannel,
  ProviderModelsResponse,
  Readiness,
  UsageRecord,
  User,
} from './types'

type ErrorEnvelope = {
  error?: {
    code?: unknown
    message?: unknown
  }
}

type RequestOptions = Omit<RequestInit, 'headers'> & {
  headers?: HeadersInit
  token?: string
}

export class ApiError extends Error {
  readonly status: number
  readonly code: string
  readonly retryAfterSeconds: number | null

  constructor(message: string, status: number, code: string, retryAfterSeconds: number | null = null) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.retryAfterSeconds = retryAfterSeconds
  }
}

function retryAfterSeconds(response: Response): number | null {
  const value = response.headers.get('Retry-After')
  if (!value) {
    return null
  }
  const seconds = Number.parseInt(value, 10)
  return Number.isFinite(seconds) && seconds > 0 ? seconds : null
}

async function responseError(response: Response): Promise<ApiError> {
  let code = 'request_failed'
  let message = `请求失败（HTTP ${response.status}）`
  const contentType = response.headers.get('Content-Type') ?? ''
  if (contentType.toLowerCase().includes('application/json')) {
    try {
      const payload = (await response.json()) as ErrorEnvelope
      if (typeof payload.error?.code === 'string' && payload.error.code !== '') {
        code = payload.error.code
      }
      if (typeof payload.error?.message === 'string' && payload.error.message !== '') {
        message = payload.error.message
      }
    } catch {
      // 保留稳定的状态码错误，避免代理返回损坏 JSON 时掩盖原始 HTTP 结果。
    }
  }
  return new ApiError(message, response.status, code, retryAfterSeconds(response))
}

async function request(path: string, options: RequestOptions = {}): Promise<Response> {
  const headers = new Headers(options.headers)
  headers.set('Accept', 'application/json')
  if (options.body !== undefined && options.body !== null && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }
  if (options.token) {
    headers.set('Authorization', `Bearer ${options.token}`)
  }

  let response: Response
  try {
    response = await fetch(path, {
      ...options,
      headers,
      credentials: 'same-origin',
      cache: 'no-store',
      referrerPolicy: 'no-referrer',
    })
  } catch (error) {
    if (error instanceof DOMException && error.name === 'AbortError') {
      throw error
    }
    throw new ApiError('无法连接到 Aster Gateway', 0, 'network_error')
  }

  if (!response.ok) {
    throw await responseError(response)
  }
  return response
}

export async function requestJSON<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const response = await request(path, options)
  const contentType = response.headers.get('Content-Type') ?? ''
  if (!contentType.toLowerCase().includes('application/json')) {
    throw new ApiError('服务返回了无法识别的响应格式', response.status, 'invalid_response')
  }
  try {
    return (await response.json()) as T
  } catch {
    throw new ApiError('服务返回了无效的 JSON 数据', response.status, 'invalid_response')
  }
}

async function requestVoid(path: string, options: RequestOptions = {}): Promise<void> {
  await request(path, options)
}

export function login(email: string, password: string, signal?: AbortSignal): Promise<LoginResponse> {
  return requestJSON<LoginResponse>('/api/v1/auth/login', {
    method: 'POST',
    body: JSON.stringify({ email, password }),
    signal,
  })
}

export function currentUser(token: string, signal?: AbortSignal): Promise<User> {
  return requestJSON<{ user: User }>('/api/v1/auth/me', { token, signal }).then((response) => response.user)
}

export function listUsers(token: string, signal?: AbortSignal): Promise<User[]> {
  return requestJSON<EntityResponse<User>>('/api/v1/admin/users', { token, signal })
    .then((response) => response.data)
}

export function createUser(token: string, input: CreateUserInput): Promise<User> {
  return requestJSON<{ user: User }>('/api/v1/admin/users', {
    method: 'POST',
    body: JSON.stringify(input),
    token,
  }).then((response) => response.user)
}

export function setUserStatus(token: string, userID: string, status: User['status']): Promise<User> {
  return requestJSON<{ user: User }>(`/api/v1/admin/users/${encodeURIComponent(userID)}/status`, {
    method: 'PATCH',
    body: JSON.stringify({ status }),
    token,
  }).then((response) => response.user)
}

export function listApiTokens(token: string, userID = '', signal?: AbortSignal): Promise<ApiToken[]> {
  const query = new URLSearchParams()
  if (userID) {
    query.set('user_id', userID)
  }
  const suffix = query.size > 0 ? `?${query.toString()}` : ''
  return requestJSON<EntityResponse<ApiToken>>(`/api/v1/admin/api-tokens${suffix}`, { token, signal })
    .then((response) => response.data)
}

export function createApiToken(token: string, input: CreateApiTokenInput): Promise<CreatedApiToken> {
  return requestJSON<CreatedApiToken>('/api/v1/admin/api-tokens', {
    method: 'POST',
    body: JSON.stringify(input),
    token,
  })
}

export function revokeApiToken(token: string, apiTokenID: string): Promise<void> {
  return requestVoid(`/api/v1/admin/api-tokens/${encodeURIComponent(apiTokenID)}`, {
    method: 'DELETE',
    token,
  })
}

export function updateApiTokenQuota(
  token: string,
  apiTokenID: string,
  outputTokenLimit: number | null,
): Promise<ApiToken> {
  return requestJSON<ApiToken>(`/api/v1/admin/api-tokens/${encodeURIComponent(apiTokenID)}/quota`, {
    method: 'PUT',
    body: JSON.stringify({ output_token_limit: outputTokenLimit }),
    token,
  })
}

export type UsageQuery = {
  userID?: string
  apiTokenID?: string
  limit?: number
}

export function listUsage(token: string, options: UsageQuery = {}, signal?: AbortSignal): Promise<UsageRecord[]> {
  const query = new URLSearchParams()
  if (options.userID) query.set('user_id', options.userID)
  if (options.apiTokenID) query.set('api_token_id', options.apiTokenID)
  if (options.limit) query.set('limit', String(options.limit))
  const suffix = query.size > 0 ? `?${query.toString()}` : ''
  return requestJSON<EntityResponse<UsageRecord>>(`/api/v1/admin/usage${suffix}`, { token, signal })
    .then((response) => response.data)
}

export type AuditEventQuery = {
  action?: string
  outcome?: string
  actorUserID?: string
  apiTokenID?: string
  limit?: number
}

export function listAuditEvents(
  token: string,
  options: AuditEventQuery = {},
  signal?: AbortSignal,
): Promise<AuditEvent[]> {
  const query = new URLSearchParams()
  if (options.action) query.set('action', options.action)
  if (options.outcome) query.set('outcome', options.outcome)
  if (options.actorUserID) query.set('actor_user_id', options.actorUserID)
  if (options.apiTokenID) query.set('api_token_id', options.apiTokenID)
  if (options.limit) query.set('limit', String(options.limit))
  const suffix = query.size > 0 ? `?${query.toString()}` : ''
  return requestJSON<EntityResponse<AuditEvent>>(`/api/v1/admin/audit-events${suffix}`, { token, signal })
    .then((response) => response.data)
}

export function listProviderChannels(token: string, signal?: AbortSignal): Promise<ProviderChannel[]> {
  return requestJSON<EntityResponse<ProviderChannel>>('/api/v1/admin/channels', { token, signal })
    .then((response) => response.data)
}

export function createProviderChannel(
  token: string,
  input: CreateProviderChannelInput,
): Promise<ProviderChannel> {
  return requestJSON<ProviderChannel>('/api/v1/admin/channels', {
    method: 'POST',
    body: JSON.stringify(input),
    token,
  })
}

export function setProviderChannelStatus(
  token: string,
  channelID: string,
  status: ProviderChannel['status'],
): Promise<ProviderChannel> {
  return requestJSON<ProviderChannel>(`/api/v1/admin/channels/${encodeURIComponent(channelID)}/status`, {
    method: 'PATCH',
    body: JSON.stringify({ status }),
    token,
  })
}

export function updateProviderChannelRouting(
  token: string,
  channelID: string,
  priority: number,
  weight: number,
): Promise<ProviderChannel> {
  return requestJSON<ProviderChannel>(`/api/v1/admin/channels/${encodeURIComponent(channelID)}/routing`, {
    method: 'PUT',
    body: JSON.stringify({ priority, weight }),
    token,
  })
}

export function rotateProviderChannelCredential(
  token: string,
  channelID: string,
  credential: string,
): Promise<void> {
  return requestVoid(`/api/v1/admin/channels/${encodeURIComponent(channelID)}/credential`, {
    method: 'PUT',
    body: JSON.stringify({ credential }),
    token,
  })
}

export function discoverProviderModels(
  token: string,
  channelID: string,
  signal?: AbortSignal,
): Promise<ProviderModelsResponse> {
  return requestJSON<ProviderModelsResponse>(
    `/api/v1/admin/channels/${encodeURIComponent(channelID)}/models`,
    { token, signal },
  )
}

async function readiness(signal: AbortSignal): Promise<boolean> {
  try {
    const result = await requestJSON<Readiness>('/readyz', { signal })
    return result.status === 'ready'
  } catch (error) {
    if (error instanceof ApiError && error.status === 503) {
      return false
    }
    throw error
  }
}

export function getDiagnostics(token: string, signal?: AbortSignal): Promise<Diagnostics> {
  return requestJSON<Diagnostics>('/api/v1/admin/diagnostics', { token, signal })
}

export async function loadDashboard(token: string, signal: AbortSignal): Promise<DashboardSnapshot> {
  const [health, ready, diagnostics, users, apiTokens, channels, usage, auditEvents] = await Promise.all([
    requestJSON<Health>('/healthz', { signal }),
    readiness(signal),
    getDiagnostics(token, signal),
    listUsers(token, signal),
    listApiTokens(token, '', signal),
    requestJSON<EntityResponse<ProviderChannel>>('/api/v1/admin/channels', { token, signal }),
    listUsage(token, { limit: 20 }, signal),
    listAuditEvents(token, { limit: 12 }, signal),
  ])
  return {
    health,
    ready,
    diagnostics,
    users,
    apiTokens,
    channels: channels.data,
    usage,
    auditEvents,
    fetchedAt: new Date(),
  }
}
