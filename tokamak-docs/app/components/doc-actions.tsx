'use client';

import { useState, useRef, useEffect } from 'react';
import { Copy, Check, ExternalLink, ChevronDown, FileText } from 'lucide-react';

function Github({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true" className={className}>
      <path d="M12 .5a11.5 11.5 0 0 0-3.64 22.41c.58.1.79-.25.79-.56v-2c-3.2.7-3.88-1.37-3.88-1.37-.52-1.33-1.28-1.69-1.28-1.69-1.04-.71.08-.7.08-.7 1.16.08 1.77 1.19 1.77 1.19 1.03 1.77 2.7 1.26 3.36.96.1-.75.4-1.26.73-1.55-2.55-.29-5.24-1.28-5.24-5.69 0-1.26.45-2.28 1.19-3.09-.12-.29-.52-1.46.11-3.05 0 0 .97-.31 3.17 1.18a11 11 0 0 1 5.77 0c2.2-1.49 3.16-1.18 3.16-1.18.63 1.59.23 2.76.11 3.05.74.81 1.18 1.83 1.18 3.09 0 4.42-2.69 5.39-5.25 5.68.41.36.78 1.06.78 2.14v3.17c0 .31.21.67.8.56A11.5 11.5 0 0 0 12 .5Z" />
    </svg>
  );
}

interface OpenItem {
  label: string;
  icon: React.ReactNode;
  href: string;
}

interface DocActionsProps {
  content: string;
  githubUrl?: string;
  rawUrl?: string;
}

export function DocActions({ content, githubUrl, rawUrl }: DocActionsProps) {
  const [copied, setCopied] = useState<'markdown' | 'link' | null>(null);
  const [copyError, setCopyError] = useState(false);
  const [open, setOpen] = useState(false);
  const dropdownRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    function handleClickOutside(e: MouseEvent) {
      if (dropdownRef.current && !dropdownRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    }
    document.addEventListener('mousedown', handleClickOutside);
    return () => document.removeEventListener('mousedown', handleClickOutside);
  }, []);

  async function copy(kind: 'markdown' | 'link') {
    setCopyError(false);
    try {
      await navigator.clipboard.writeText(kind === 'markdown' ? content : window.location.href);
      setCopied(kind);
      setTimeout(() => setCopied(null), 2000);
    } catch {
      setCopied(null);
      setCopyError(true);
    }
  }

  const openItems: OpenItem[] = [
    ...(githubUrl
      ? [{ label: 'Open in GitHub', icon: <Github className="h-4 w-4" />, href: githubUrl }]
      : []),
    ...(rawUrl
      ? [{ label: 'View as Markdown', icon: <FileText className="h-4 w-4" />, href: rawUrl }]
      : []),
  ];

  const btn =
    'flex items-center gap-1.5 rounded-md border border-fd-border px-3 py-1.5 text-sm text-fd-muted-foreground transition-colors hover:bg-fd-accent hover:text-fd-foreground';

  return (
    <div className="not-prose">
      <div className="mb-4 flex flex-wrap items-center gap-2">
        <button onClick={() => void copy('markdown')} className={btn}>
          {copied === 'markdown' ? (
            <Check className="h-3.5 w-3.5" />
          ) : (
            <Copy className="h-3.5 w-3.5" />
          )}
          {copied === 'markdown' ? 'Copied!' : 'Copy Markdown'}
        </button>
        <button onClick={() => void copy('link')} className={btn}>
          {copied === 'link' ? <Check className="h-3.5 w-3.5" /> : <Copy className="h-3.5 w-3.5" />}
          {copied === 'link' ? 'Link copied!' : 'Copy link'}
        </button>

        {openItems.length > 0 && (
          <div className="relative" ref={dropdownRef}>
            <button onClick={() => setOpen((v) => !v)} aria-expanded={open} className={btn}>
              Open
              <ChevronDown className="h-3.5 w-3.5" />
            </button>

            {open && (
              <div className="absolute left-0 top-full z-50 mt-1 min-w-48 rounded-lg border border-fd-border bg-fd-popover py-1 shadow-lg">
                {openItems.map((item) => (
                  <a
                    key={item.label}
                    href={item.href}
                    target="_blank"
                    rel="noreferrer noopener"
                    onClick={() => setOpen(false)}
                    className="flex items-center justify-between gap-3 px-3 py-2 text-sm text-fd-popover-foreground transition-colors hover:bg-fd-accent"
                  >
                    <span className="flex items-center gap-2.5">
                      {item.icon}
                      {item.label}
                    </span>
                    <ExternalLink className="h-3.5 w-3.5 text-fd-muted-foreground" />
                  </a>
                ))}
              </div>
            )}
          </div>
        )}
      </div>
      {copyError && <p role="alert" className="mb-4 text-sm">Could not copy. Select the page text or copy the address from your browser.</p>}
      <span role="status" className="sr-only">{copied ? `${copied === 'link' ? 'Page link' : 'Markdown'} copied.` : ''}</span>
      <hr className="border-fd-border" />
    </div>
  );
}
