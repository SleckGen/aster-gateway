import type {
  ApiToken,
  AuditEvent,
  DashboardSnapshot,
  EntityResponse,
  Health,
  LoginResponse,
  ProviderChannel,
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

export async function requestJSON<T>(path: string, options: RequestOptions = {}): Promise<T> {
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

export async function loadDashboard(token: string, signal: AbortSignal): Promise<DashboardSnapshot> {
  const [health, ready, users, apiTokens, channels, usage, auditEvents] = await Promise.all([
    requestJSON<Health>('/healthz', { signal }),
    readiness(signal),
    requestJSON<EntityResponse<User>>('/api/v1/admin/users', { token, signal }),
    requestJSON<EntityResponse<ApiToken>>('/api/v1/admin/api-tokens', { token, signal }),
    requestJSON<EntityResponse<ProviderChannel>>('/api/v1/admin/channels', { token, signal }),
    requestJSON<EntityResponse<UsageRecord>>('/api/v1/admin/usage?limit=20', { token, signal }),
    requestJSON<EntityResponse<AuditEvent>>('/api/v1/admin/audit-events?limit=12', { token, signal }),
  ])
  return {
    health,
    ready,
    users: users.data,
    apiTokens: apiTokens.data,
    channels: channels.data,
    usage: usage.data,
    auditEvents: auditEvents.data,
    fetchedAt: new Date(),
  }
}
