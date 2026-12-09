// A row's less-used actions behind one "More" button, so a row shows only
// its main action beside it. The menu is drawn over the page (a portal,
// placed by the button), since lists clip what overflows them. It closes on
// a choice, Escape, a click beside it, or scrolling; focus moves into it
// on opening and back to the button on closing. Up and down arrows move
// between items.
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { Icon } from './Icon'

export type RowMenuItem =
  | { label: ReactNode; onSelect: () => void; title?: string; danger?: boolean; disabled?: boolean; hidden?: boolean }
  | 'divider'

const WIDTH = 224 // w-56

export function RowMenu({ label, items }: { label: string; items: RowMenuItem[] }) {
  const [open, setOpen] = useState(false)
  const [pos, setPos] = useState<{ top?: number; bottom?: number; left: number } | null>(null)
  const button = useRef<HTMLButtonElement>(null)
  const menu = useRef<HTMLDivElement>(null)

  // Dividers only between shown items: none first, last or doubled.
  const shown = items
    .filter((i) => i === 'divider' || !i.hidden)
    .filter((i, n, all) => i !== 'divider' || (n > 0 && n < all.length - 1 && all[n - 1] !== 'divider'))

  const close = (refocus = true) => {
    setOpen(false)
    if (refocus) button.current?.focus()
  }

  // Below the button, right-aligned to it; above when there's no room.
  useLayoutEffect(() => {
    if (!open || !button.current) return
    const r = button.current.getBoundingClientRect()
    const left = Math.max(8, Math.min(r.right - WIDTH, window.innerWidth - WIDTH - 8))
    const height = menu.current?.offsetHeight || 0
    setPos(r.bottom + 4 + height > window.innerHeight - 8 && r.top - 4 - height > 8 ? { bottom: window.innerHeight - r.top + 4, left } : { top: r.bottom + 4, left })
  }, [open])

  useEffect(() => {
    if (!open) return
    menu.current?.querySelector<HTMLButtonElement>('[role=menuitem]:not(:disabled)')?.focus()
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') close()
      if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return
      e.preventDefault()
      const all = [...(menu.current?.querySelectorAll<HTMLButtonElement>('[role=menuitem]:not(:disabled)') || [])]
      const at = all.indexOf(document.activeElement as HTMLButtonElement)
      all[(at + (e.key === 'ArrowDown' ? 1 : -1) + all.length) % all.length]?.focus()
    }
    const onScroll = (e: Event) => {
      if (!menu.current?.contains(e.target as Node)) close(false)
    }
    const onResize = () => close(false)
    window.addEventListener('keydown', onKey)
    window.addEventListener('scroll', onScroll, true)
    window.addEventListener('resize', onResize)
    return () => {
      window.removeEventListener('keydown', onKey)
      window.removeEventListener('scroll', onScroll, true)
      window.removeEventListener('resize', onResize)
    }
  }, [open])

  return (
    <>
      <button
        ref={button}
        type="button"
        className="btn btn-tertiary btn-sm"
        aria-label={label}
        aria-haspopup="menu"
        aria-expanded={open}
        title="More actions"
        onClick={() => {
          setPos(null)
          setOpen((v) => !v)
        }}
      >
        <Icon name="more" size={18} />
      </button>
      {open &&
        createPortal(
          <>
            <button type="button" aria-label="Close menu" tabIndex={-1} className="fixed inset-0 z-40 cursor-default" onClick={() => close()} />
            <div
              ref={menu}
              role="menu"
              aria-label={label}
              style={{ width: WIDTH, ...(pos || { top: -9999, left: -9999 }) }}
              className="fixed z-50 rounded-xl border border-neutral-200 bg-white p-1.5 shadow-lg ring-1 ring-black/5 dark:border-neutral-700 dark:bg-neutral-800 dark:ring-white/10"
            >
              {shown.map((item, n) =>
                item === 'divider' ? (
                  <div key={n} role="separator" className="my-1 border-t border-neutral-100 dark:border-neutral-700" />
                ) : (
                  <button
                    key={n}
                    type="button"
                    role="menuitem"
                    title={item.title}
                    disabled={item.disabled}
                    className={`block min-h-11 w-full rounded-lg px-2.5 py-1.5 text-left text-sm font-medium transition-colors focus:outline-none disabled:opacity-50 md:min-h-0 ${
                      item.danger
                        ? 'text-red-600 hover:bg-red-50 focus:bg-red-50 dark:text-red-400 dark:hover:bg-red-950/40 dark:focus:bg-red-950/40'
                        : 'text-neutral-600 hover:bg-neutral-100 hover:text-neutral-900 focus:bg-neutral-100 focus:text-neutral-900 dark:text-neutral-300 dark:hover:bg-neutral-700/70 dark:hover:text-neutral-100 dark:focus:bg-neutral-700/70 dark:focus:text-neutral-100'
                    }`}
                    onClick={() => {
                      close()
                      item.onSelect()
                    }}
                  >
                    {item.label}
                  </button>
                ),
              )}
            </div>
          </>,
          document.body,
        )}
    </>
  )
}
