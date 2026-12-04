import { useEffect, useId, useRef, useState } from 'react';
import { Check, ChevronDown } from 'lucide-react';

interface Option {
  value: string;
  label: string;
}

interface MultiSelectProps {
  /** What the options are, plural and lower case: "machines", "models". */
  noun: string;
  options: Option[];
  selected: string[];
  onChange: (selected: string[]) => void;
  className?: string;
}

/**
 * A dropdown of checkboxes. Nothing selected means everything, and the
 * button says so: "All machines" rather than an empty box.
 */
export function MultiSelect({ noun, options, selected, onChange, className = '' }: MultiSelectProps) {
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const listId = useId();

  useEffect(() => {
    if (!open) return;
    const onDown = (event: MouseEvent) => {
      if (!root.current?.contains(event.target as Node)) setOpen(false);
    };
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setOpen(false);
    };
    document.addEventListener('mousedown', onDown);
    document.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      document.removeEventListener('keydown', onKey);
    };
  }, [open]);

  const toggle = (value: string) =>
    onChange(selected.includes(value) ? selected.filter((v) => v !== value) : [...selected, value]);

  const summary = selected.length === 0
    ? `All ${noun}`
    : selected.length === 1
      ? options.find((o) => o.value === selected[0])?.label ?? selected[0]
      : `${selected.length} ${noun}`;

  return (
    <div ref={root} className={`relative ${className}`}>
      <button
        type="button"
        onClick={() => setOpen((o) => !o)}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={listId}
        aria-label={`Filter by ${noun}: ${summary}`}
        className={`flex min-h-10 w-full items-center justify-between gap-2 rounded-lg border bg-slate-900 px-3 text-left text-sm outline-none focus:border-blue-500 focus:ring-2 focus:ring-blue-500/20 ${selected.length ? 'border-blue-700 text-blue-100' : 'border-slate-700 text-slate-200'}`}
      >
        <span className="truncate">{summary}</span>
        <ChevronDown aria-hidden="true" size={15} className="shrink-0 text-slate-400" />
      </button>
      {open && (
        <div
          id={listId}
          role="listbox"
          aria-multiselectable="true"
          className="absolute right-0 z-30 mt-1 max-h-80 min-w-full overflow-y-auto rounded-lg border border-slate-700 bg-slate-900 py-1 shadow-xl sm:w-max sm:max-w-md"
        >
          <button
            type="button"
            role="option"
            aria-selected={selected.length === 0}
            onClick={() => onChange([])}
            className="flex w-full items-center gap-2 px-3 py-2 text-left text-sm text-slate-300 hover:bg-slate-800"
          >
            <span className={`flex h-4 w-4 shrink-0 items-center justify-center rounded border ${selected.length === 0 ? 'border-blue-500 bg-blue-600' : 'border-slate-600'}`}>
              {selected.length === 0 && <Check aria-hidden="true" size={12} className="text-white" />}
            </span>
            All {noun}
          </button>
          <div className="my-1 border-t border-slate-800" />
          {options.map((o) => {
            const on = selected.includes(o.value);
            return (
              <button
                key={o.value}
                type="button"
                role="option"
                aria-selected={on}
                onClick={() => toggle(o.value)}
                className="flex w-full items-center gap-2 px-3 py-2 text-left text-sm text-slate-200 hover:bg-slate-800"
              >
                <span className={`flex h-4 w-4 shrink-0 items-center justify-center rounded border ${on ? 'border-blue-500 bg-blue-600' : 'border-slate-600'}`}>
                  {on && <Check aria-hidden="true" size={12} className="text-white" />}
                </span>
                <span className="break-all">{o.label}</span>
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
}
