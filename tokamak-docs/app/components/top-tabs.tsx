'use client';

import Link from 'fumadocs-core/link';
import { usePathname } from 'fumadocs-core/framework';
import { ThemeToggle } from './theme-toggle';

const TABS = [
  { title: 'Docs', prefix: '/getting-started', url: '/getting-started/introduction', icon: '/docs/images/Content-Files-Pencil-Ruler--Streamline-Pixel.svg' },
  { title: 'API Reference', prefix: '/developers', url: '/developers', icon: '/docs/images/Coding-Apps-Websites-Programming-Browser--Streamline-Pixel.svg' },
];

export function TopTabs({ logo }: { logo: React.ReactNode }) {
  const pathname = usePathname();

  return (
    <nav className="sticky top-0 z-30 border-b bg-fd-background/95 backdrop-blur-sm h-[var(--top-tabs-height)] max-md:hidden">
      <div className="flex items-center h-full w-full max-w-[97rem] mx-auto">
        <div className="flex items-center px-4 shrink-0 w-[268px]">
          {logo}
        </div>
        <div className="flex items-center gap-2 h-full px-4 md:px-6 xl:px-8">
          {TABS.map((tab) => {
            const isActive = pathname.startsWith(tab.prefix);
            return (
              <Link
                key={tab.prefix}
                href={tab.url}
                className={`inline-flex items-center gap-1.5 px-3 py-1.5 text-sm font-medium rounded-lg transition-colors text-nowrap ${
                  isActive
                    ? 'bg-fd-accent text-fd-accent-foreground'
                    : 'text-fd-muted-foreground hover:bg-fd-accent hover:text-fd-accent-foreground'
                }`}
              >
                <img src={tab.icon} alt="" width={16} height={16} className="size-4 shrink-0 object-contain" />
                {tab.title}
              </Link>
            );
          })}
        </div>
        <div className="ml-auto shrink-0 pr-3">
          <ThemeToggle />
        </div>
      </div>
    </nav>
  );
}
