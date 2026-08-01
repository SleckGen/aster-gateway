import { useEffect, useId, type ReactNode } from 'react'
import { Icon } from './Icon'

type ModalProps = {
  title: string
  description?: string
  busy?: boolean
  wide?: boolean
  onClose: () => void
  children: ReactNode
}

export function Modal({ title, description, busy = false, wide = false, onClose, children }: ModalProps) {
  const titleID = useId()
  const descriptionID = useId()

  useEffect(() => {
    const previousOverflow = document.body.style.overflow
    document.body.style.overflow = 'hidden'
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !busy) {
        onClose()
      }
    }
    document.addEventListener('keydown', handleKeyDown)
    return () => {
      document.body.style.overflow = previousOverflow
      document.removeEventListener('keydown', handleKeyDown)
    }
  }, [busy, onClose])

  return (
    <div
      className="modal-backdrop"
      onMouseDown={(event) => {
        if (event.currentTarget === event.target && !busy) {
          onClose()
        }
      }}
    >
      <section
        aria-describedby={description ? descriptionID : undefined}
        aria-labelledby={titleID}
        aria-modal="true"
        className={`modal${wide ? ' modal--wide' : ''}`}
        role="dialog"
      >
        <header className="modal__header">
          <div>
            <h2 id={titleID}>{title}</h2>
            {description && <p id={descriptionID}>{description}</p>}
          </div>
          <button
            aria-label="关闭对话框"
            className="icon-button"
            disabled={busy}
            onClick={onClose}
            type="button"
          >
            <Icon name="close" />
          </button>
        </header>
        <div className="modal__body">{children}</div>
      </section>
    </div>
  )
}
