import { useRef, useState, type FormEvent } from 'react'
import { ApiError } from '../api/client'
import { Brand } from './Brand'
import { Icon } from './Icon'

type LoginPageProps = {
  onLogin: (email: string, password: string, signal?: AbortSignal) => Promise<void>
}

function loginErrorMessage(error: unknown): string {
  if (!(error instanceof ApiError)) {
    return '登录失败，请稍后重试'
  }
  if (error.code === 'invalid_credentials' || error.status === 401) {
    return '邮箱或密码不正确'
  }
  if (error.code === 'rate_limit_exceeded' || error.status === 429) {
    return error.retryAfterSeconds
      ? `尝试过于频繁，请在 ${error.retryAfterSeconds} 秒后重试`
      : '尝试过于频繁，请稍后重试'
  }
  if (error.code === 'admin_access_required' || error.status === 403) {
    return '当前账号没有管理后台权限'
  }
  if (error.code === 'network_error') {
    return '无法连接到网关服务，请确认后端已经启动'
  }
  return '登录失败，请稍后重试'
}

export function LoginPage({ onLogin }: LoginPageProps) {
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const controllerRef = useRef<AbortController | null>(null)

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (submitting) {
      return
    }
    const form = event.currentTarget
    const data = new FormData(form)
    const email = String(data.get('email') ?? '').trim()
    const password = String(data.get('password') ?? '')
    if (!email || !password) {
      setError('请输入邮箱和密码')
      return
    }

    controllerRef.current?.abort()
    const controller = new AbortController()
    controllerRef.current = controller
    setSubmitting(true)
    setError(null)
    try {
      await onLogin(email, password, controller.signal)
      form.reset()
    } catch (loginError) {
      if (loginError instanceof DOMException && loginError.name === 'AbortError') {
        return
      }
      setError(loginErrorMessage(loginError))
      const passwordInput = form.elements.namedItem('password')
      if (passwordInput instanceof HTMLInputElement) {
        passwordInput.value = ''
        passwordInput.focus()
      }
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <main className="login-layout">
      <section className="login-story" aria-labelledby="login-story-title">
        <Brand />
        <div className="login-story__content">
          <p className="eyebrow">MODEL OPERATIONS · CONTROL PLANE</p>
          <h1 id="login-story-title">让每一次模型连接，都保持清晰可控。</h1>
          <p>
            在统一入口查看渠道状态、访问凭据、调用用量与安全事件。所有上游连接只使用经过明确授权的服务商凭据。
          </p>
        </div>
        <div className="login-story__signal" aria-hidden="true">
          <span className="signal-line" />
          <span className="signal-orbit signal-orbit--one" />
          <span className="signal-orbit signal-orbit--two" />
          <span className="signal-core">AG</span>
        </div>
        <div className="login-story__footer">
          <span>Independent infrastructure</span>
          <span>Go · React · TypeScript</span>
        </div>
      </section>

      <section className="login-panel" aria-labelledby="login-title">
        <div className="login-card">
          <div className="login-card__heading">
            <span className="login-card__icon"><Icon name="shield" size={20} /></span>
            <div>
              <p className="eyebrow">SECURE ADMIN ACCESS</p>
              <h2 id="login-title">登录管理后台</h2>
            </div>
          </div>
          <p className="login-card__intro">使用已启用的管理员账号继续。</p>

          <form className="login-form" onSubmit={handleSubmit} noValidate>
            <label htmlFor="email">管理员邮箱</label>
            <input
              autoComplete="username"
              autoFocus
              id="email"
              name="email"
              placeholder="admin@example.com"
              type="email"
              aria-invalid={error ? 'true' : undefined}
              aria-describedby={error ? 'login-error' : undefined}
            />

            <label htmlFor="password">密码</label>
            <input
              autoComplete="current-password"
              id="password"
              name="password"
              placeholder="输入管理员密码"
              type="password"
              aria-invalid={error ? 'true' : undefined}
              aria-describedby={error ? 'login-error' : undefined}
            />

            {error && <div className="form-error" id="login-error" role="alert">{error}</div>}

            <button className="button button--primary login-submit" disabled={submitting} type="submit">
              <span>{submitting ? '正在验证…' : '进入控制台'}</span>
              {!submitting && <Icon name="arrow" size={17} />}
            </button>
          </form>

          <p className="login-card__notice">
            会话仅保留在当前浏览器标签页，关闭标签页后需要重新登录。
          </p>
        </div>
      </section>
    </main>
  )
}
