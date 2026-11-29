import { RootProvider } from 'fumadocs-ui/provider/next';
import { DocsLayout } from 'fumadocs-ui/layouts/docs';
import type { ReactNode } from 'react';
import type { Metadata } from 'next';
import { source } from '@/lib/source';
import { Bot, Home } from 'lucide-react';
import { ThemeToggle } from '@/app/components/theme-toggle';
import { TopTabs } from '@/app/components/top-tabs';
import type { Item, Node, Root } from 'fumadocs-core/page-tree';
import './global.css';

type LogoConfig = { src: string; darkSrc?: string; alt: string; invert?: boolean };

const ROOT_TAB_ICONS: Record<string, string> = {
  'Docs': '/docs/images/Content-Files-Pencil-Ruler--Streamline-Pixel.svg',
  'API Reference': '/docs/images/Coding-Apps-Websites-Programming-Browser--Streamline-Pixel.svg',
};

const AGENT_SIDEBAR_LOGOS: Record<string, LogoConfig> = {
  '/getting-started/coding-agents/claude-code': { src: '/docs/images/claude-logo.png', alt: 'Claude' },
  '/getting-started/coding-agents/claude-cowork': { src: '/docs/images/claude-logo.png', alt: 'Claude' },
  '/getting-started/coding-agents/codex': { src: '/docs/images/openai-logo.svg', alt: 'Codex', invert: true },
  '/getting-started/coding-agents/codex-app': { src: '/docs/images/openai-logo.svg', alt: 'Codex', invert: true },
  '/getting-started/coding-agents/opencode': {
    src: '/docs/images/opencode-logo-light.svg',
    darkSrc: '/docs/images/opencode-logo-dark.svg',
    alt: 'OpenCode',
  },
  '/getting-started/coding-agents/pi': { src: '/docs/images/pi-logo.svg', alt: 'Pi', invert: true },
};

function makeSidebarIcon(logo: LogoConfig) {
  const baseClass = 'size-4 shrink-0 me-2';
  if (logo.darkSrc) {
    return (
      <span key="icon" className="contents">
        <img src={logo.src} alt={logo.alt} width={16} height={16} className={`${baseClass} dark:hidden`} />
        <img src={logo.darkSrc} alt={logo.alt} width={16} height={16} className={`${baseClass} hidden dark:block`} />
      </span>
    );
  }
  return (
    <img
      key="icon"
      src={logo.src}
      alt={logo.alt}
      width={16}
      height={16}
      className={logo.invert ? `${baseClass} dark:invert` : baseClass}
    />
  );
}

function injectIcons(nodes: Node[]): Node[] {
  return nodes.map((node) => {
    if (node.type === 'page') {
      const logo = AGENT_SIDEBAR_LOGOS[(node as Item).url];
      if (logo) return { ...node, icon: makeSidebarIcon(logo) };
      if (['deepseek-harness', 'copilot', 'droid', 'oh-my-pi', 'jan-agent'].some(
        (slug) => node.url === `/getting-started/coding-agents/${slug}`,
      )) return { ...node, icon: <Bot className="size-4 shrink-0 me-2" aria-hidden="true" /> };
    } else if (node.type === 'folder') {
      const tabIconSrc = ROOT_TAB_ICONS[node.name as string];
      const tabIcon = tabIconSrc ? (
        <img src={tabIconSrc} alt={node.name as string} width={16} height={16} className="size-4 shrink-0 object-contain" />
      ) : undefined;
      return {
        ...node,
        ...(tabIcon ? { icon: tabIcon } : {}),
        children: injectIcons(node.children),
      };
    }
    return node;
  });
}

function withAgentIcons(tree: Root): Root {
  // Fumadocs adds unlisted pages back as fallback tabs. Keep legacy URLs
  // available through the source, but show only the configured navigation.
  return { ...tree, fallback: undefined, children: injectIcons(tree.children) };
}

const MAIN_SITE_URL = process.env.NEXT_PUBLIC_MAIN_SITE_URL || 'http://localhost:3001';

export const metadata: Metadata = {
  metadataBase: new URL(`${MAIN_SITE_URL}/docs`),
  title: {
    template: '%s | Tokamak Docs',
    default: 'Tokamak Documentation',
  },
  description: 'Tokamak AI API router: connect applications, organize teams, understand usage and manage budgets and credit.',
  icons: {
    icon: '/favicon/favicon.ico',
    apple: '/favicon/apple-touch-icon.png',
  },
};

const logoImages = (
  <>
    <span className="inline-flex items-center h-5" role="img" aria-label="Tokamak Docs"><img src="/docs/images/tokamak-wordmark.svg" alt="" aria-hidden="true" className="h-full w-auto dark:invert" /></span>
    
  </>
);

const logo = (
  <a href="/docs/getting-started/introduction" className="inline-flex items-center gap-2.5">
    {logoImages}
  </a>
);

export default function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en" suppressHydrationWarning>
      <body>
        <RootProvider
          theme={{
            defaultTheme: 'dark',
          }}
          search={{
            options: {
              type: 'static',
              api: '/docs/api/search',
            },
          }}
        >
          <TopTabs logo={logo} />
          <DocsLayout
            tree={withAgentIcons(source.pageTree)}
            tabMode="top"
            themeSwitch={{ enabled: false }}
            nav={{ title: logoImages, url: '/' }}
            sidebar={{
              collapsible: false,
              defaultOpenLevel: 1,
              footer: (
                <a
                  href={MAIN_SITE_URL}
                  className="flex items-center gap-2 px-2 py-2 text-sm text-fd-muted-foreground hover:text-fd-foreground transition-colors"
                >
                  <Home className="h-4 w-4" />
                  Back to Home
                </a>
              ),
            }}
          >
            {children}
          </DocsLayout>
        </RootProvider>
      </body>
    </html>
  );
}
