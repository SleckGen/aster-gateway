import { useEffect, useState } from 'react'

type Health = {
  status: string
  service: string
  version: string
}

type HealthState =
  | { phase: 'loading' }
  | { phase: 'online'; data: Health }
  | { phase: 'offline' }

const milestones = [
  { label: 'Client access', detail: 'One-time API tokens with verification and revocation', state: 'active' },
  {
    label: 'Provider fabric',
    detail: 'Encrypted channels, live discovery, and isolated provider credentials',
    state: 'active',
  },
  {
    label: 'Stream transport',
    detail: 'SSE framing, cancellation, bounded lifetimes, and immediate flushing',
    state: 'active',
  },
  {
    label: 'Responses protocol',
    detail: 'Transparent JSON and typed SSE events for the OpenAI Responses API',
    state: 'active',
  },
]

export function App() {
  const [health, setHealth] = useState<HealthState>({ phase: 'loading' })

  useEffect(() => {
    const controller = new AbortController()

    void fetch('/healthz', { signal: controller.signal })
      .then(async (response) => {
        if (!response.ok) {
          throw new Error(`Health request failed with ${response.status}`)
        }
        return (await response.json()) as Health
      })
      .then((data) => setHealth({ phase: 'online', data }))
      .catch((error: unknown) => {
        if (error instanceof DOMException && error.name === 'AbortError') {
          return
        }
        setHealth({ phase: 'offline' })
      })

    return () => controller.abort()
  }, [])

  return (
    <main className="shell">
      <nav className="nav" aria-label="Primary navigation">
        <a className="brand" href="#top" aria-label="Aster Gateway home">
          <span className="brand-mark">AG</span>
          <span>Aster Gateway</span>
        </a>
        <span className="capability-chip">CHAT · RESPONSES · STREAMING READY</span>
      </nav>

      <section className="hero" id="top">
        <div className="eyebrow">INDEPENDENT MODEL INFRASTRUCTURE</div>
        <h1>One calm surface for every authorized model connection.</h1>
        <p className="lead">
          A clean-room gateway built for transparent routing, measurable usage, and deliberate operations.
        </p>

        <div className={`health health--${health.phase}`} role="status" aria-live="polite">
          <span className="health-light" />
          {health.phase === 'loading' && <span>Checking gateway</span>}
          {health.phase === 'offline' && <span>Backend is not running</span>}
          {health.phase === 'online' && (
            <>
              <span>Gateway online</span>
              <code>{health.data.version}</code>
            </>
          )}
        </div>
      </section>

      <section className="milestones" aria-labelledby="milestone-title">
        <div className="section-heading">
          <span>CAPABILITY MAP</span>
          <h2 id="milestone-title">A foundation designed to grow without shortcuts.</h2>
        </div>
        <div className="milestone-grid">
          {milestones.map((milestone, index) => (
            <article className="milestone" key={milestone.label}>
              <span className="milestone-number">0{index + 1}</span>
              <div>
                <h3>{milestone.label}</h3>
                <p>{milestone.detail}</p>
              </div>
              <span className={`state state--${milestone.state}`}>{milestone.state}</span>
            </article>
          ))}
        </div>
      </section>

      <footer>
        <span>Built as an independent implementation.</span>
        <span>Go · React · TypeScript</span>
      </footer>
    </main>
  )
}
