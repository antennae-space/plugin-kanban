// Consolidate (docs/design/consolidation.md): the dialog of the Board that starts a
// consolidation. It lists the tickets processed and not consolidated yet (all checked), adds
// one by its number, estimates what the session reads, lists the past consolidations; Start
// creates the ticket of kind consolidation, starts it, and opens its session.
import { createMemo, createResource, createSignal, For, Show } from 'solid-js'
import { getTicket, openTicket, statusLabels, type Summary, type Ticket } from './state'
import { startDevelopment, startWorkSession } from './sessions'
import { runClaude } from './claude'
import { canRollBack, rollBackConsolidation } from './actions'
import { tierOf } from './route'
import { errorToast, fmtDate, Modal, request, t } from './plugin'

interface Candidate extends Summary {
  /** About what a session reads to consolidate it: its texts and its conversations. */
  tokens: number
}
type State = 'proposed' | 'merged' | 'rejected' | 'rolled_back'
interface Past extends Summary {
  sourceCount: number
  state: State
}

const stateNames: Record<State, string> = { proposed: 'Proposed', merged: 'Merged', rejected: 'Rejected', rolled_back: 'Rolled back' }

const candidates = () => request<{ candidates: Candidate[]; past: Past[] }>('kanban.consolidation.candidates', {})
const candidate = (id: number) => request<{ candidate: Candidate }>('kanban.consolidation.candidates', { id })
const createConsolidation = (sources: number[]) => request<Ticket>('kanban.consolidation.create', { sources })

/** A size of tokens as an order of size: 800, 12k, 1.4M. */
const roughly = (n: number) => (n < 1000 ? String(n) : n < 1e6 ? `${Math.round(n / 1000)}k` : `${(n / 1e6).toFixed(1)}M`)

export function Consolidate(props: { onClose: () => void }) {
  const [data, { refetch }] = createResource(candidates)
  // Tickets added by hand, and those unchecked.
  const [added, setAdded] = createSignal<Candidate[]>([])
  const [unchecked, setUnchecked] = createSignal<Set<number>>(new Set())
  const [number, setNumber] = createSignal('')
  const [busy, setBusy] = createSignal(false)
  const list = createMemo(() => [...(data()?.candidates ?? []), ...added()])
  const checked = () => list().filter((c) => !unchecked().has(c.id))
  const tokens = () => checked().reduce((n, c) => n + c.tokens, 0)
  const toggle = (id: number) => {
    const s = new Set(unchecked())
    if (s.has(id)) s.delete(id)
    else s.add(id)
    setUnchecked(s)
  }
  const add = async () => {
    const id = Number(number().replace('#', '').trim())
    if (!id) return
    if (list().some((c) => c.id === id)) {
      setNumber('')
      return
    }
    try {
      setAdded([...added(), (await candidate(id)).candidate])
      setNumber('')
    } catch (err) {
      errorToast(err)
    }
  }
  const start = async (claude: boolean) => {
    if (busy() || !checked().length) return
    setBusy(true)
    try {
      const tk = await createConsolidation(checked().map((c) => c.id))
      // The ticket is not opened: its tab would take the place of the Board, whose frame runs
      // the start of the session.
      props.onClose()
      const x = tierOf(tk.complexity)
      if (!claude) return void (await startWorkSession(tk, 'consolidation', undefined, false, undefined, x.effort))
      if (await startDevelopment(tk)) runClaude(await getTicket(tk.id), 'consolidate', undefined, x.claude)
    } catch (err) {
      errorToast(err)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Modal
      title={t('Consolidate')}
      onClose={props.onClose}
      footer={
        <>
          <button class="btn" onClick={props.onClose}>
            {t('Cancel')}
          </button>
          <button class="btn" disabled={busy() || !checked().length} onClick={() => void start(true)} data-testid="consolidate-claude">
            {t('Start with Claude Code')}
          </button>
          <button class="btn primary" disabled={busy() || !checked().length} onClick={() => void start(false)} data-testid="consolidate-start">
            {t('Start')}
          </button>
        </>
      }
    >
      <div class="form kb-consolidate" data-testid="consolidate">
        <p class="muted small">
          {t('A session reads these tickets and proposes their durable lessons as commits to the instructions of the project (AGENTS.md, READMEs, skills, glossary). You review and merge them like a ticket.')}
        </p>
        <Show when={!data.loading} fallback={<p class="muted small">{t('Loading…')}</p>}>
          <For each={list()} fallback={<p class="muted small" data-testid="consolidate-none">{t('No ticket processed since the last consolidation.')}</p>}>
            {(c) => (
              <label class="tk-row" data-testid="consolidate-candidate">
                <input type="checkbox" checked={!unchecked().has(c.id)} onChange={() => toggle(c.id)} />
                <span class={`kb-dot st-${c.status}`} />
                <span class="ellipsis small">
                  #{c.id} {c.title}
                </span>
                <span class="grow" />
                <span class="muted small">{statusLabels[c.status]}</span>
                <span class="muted small" title={t('About the tokens the session reads for this ticket')}>
                  {roughly(c.tokens)}
                </span>
              </label>
            )}
          </For>
        </Show>
        {/* No form: the frame is sandboxed without allow-forms. */}
        <div class="field-row">
          <input
            class="small"
            placeholder={t('#number')}
            value={number()}
            onInput={(e) => setNumber(e.currentTarget.value)}
            onKeyDown={(e) => e.key === 'Enter' && void add()}
            data-testid="consolidate-add-input"
          />
          <button class="btn small" disabled={!number().trim()} onClick={() => void add()} data-testid="consolidate-add">
            {t('Add a ticket…')}
          </button>
          <span class="grow" />
          <span class="small" data-testid="consolidate-estimate">
            {t('{n} ticket(s), about {tokens} tokens to read', { n: checked().length, tokens: roughly(tokens()) })}
          </span>
        </div>
        <Show when={data()?.past.length}>
          <h4>{t('Past consolidations')}</h4>
          <For each={data()?.past ?? []}>
            {(c) => (
              <div class="tk-row" data-testid="consolidate-past">
                <button
                  class="link ellipsis small"
                  onClick={() => {
                    openTicket(c.id)
                    props.onClose()
                  }}
                >
                  #{c.id} {c.title}
                </button>
                <span class="grow" />
                <span class="muted small">{t('{n} source(s)', { n: c.sourceCount })}</span>
                <span class="muted small">{fmtDate(c.created)}</span>
                <span class={`kb-cons-state s-${c.state}`} data-testid="consolidate-past-state">
                  {t(stateNames[c.state])}
                </span>
                <Show when={canRollBack(c)}>
                  <button
                    class="btn small"
                    onClick={async () => {
                      await rollBackConsolidation(c)
                      refetch()
                    }}
                    data-testid="consolidate-rollback"
                  >
                    {t('Roll back')}
                  </button>
                </Show>
              </div>
            )}
          </For>
        </Show>
      </div>
    </Modal>
  )
}
