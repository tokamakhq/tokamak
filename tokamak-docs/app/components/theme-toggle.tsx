'use client';

import { useTheme } from 'next-themes';
import { Sun, Moon } from 'lucide-react';
import { type ComponentProps } from 'react';

export function ThemeToggle({ className, ...props }: ComponentProps<'button'>) {
  const { resolvedTheme, setTheme } = useTheme();

  return (
    <button
      type="button"
      className={`inline-flex items-center justify-center rounded-md p-1.5 text-fd-muted-foreground hover:text-fd-foreground hover:bg-fd-accent transition-colors ${className ?? ''}`}
      onClick={() => setTheme(resolvedTheme === 'dark' ? 'light' : 'dark')}
      aria-label="Toggle theme"
      {...props}
    >
      <Sun className="h-[18px] w-[18px] rotate-0 scale-100 transition-transform dark:-rotate-90 dark:scale-0" />
      <Moon className="absolute h-[18px] w-[18px] rotate-90 scale-0 transition-transform dark:rotate-0 dark:scale-100" />
    </button>
  );
}
