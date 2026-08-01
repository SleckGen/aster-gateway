const SESSION_TOKEN_KEY = 'aster-gateway.console.session.v1'

export function readSessionToken(): string | null {
  try {
    const token = window.sessionStorage.getItem(SESSION_TOKEN_KEY)
    return token && token.trim() !== '' ? token : null
  } catch {
    return null
  }
}

export function writeSessionToken(token: string): void {
  try {
    window.sessionStorage.setItem(SESSION_TOKEN_KEY, token)
  } catch {
    // 内存会话仍然可用；隐私模式或存储配额不应阻止当前页面登录。
  }
}

export function clearSessionToken(): void {
  try {
    window.sessionStorage.removeItem(SESSION_TOKEN_KEY)
  } catch {
    // 存储不可用时无需额外恢复动作。
  }
}
