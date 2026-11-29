import {
  DocsPage,
  DocsBody,
  DocsTitle,
  DocsDescription,
} from 'fumadocs-ui/page';
import { notFound } from 'next/navigation';
import { source } from '@/lib/source';
import defaultMdxComponents from 'fumadocs-ui/mdx';
import type { Metadata } from 'next';
import fs from 'node:fs';
import path from 'node:path';
import { DocActions } from '@/app/components/doc-actions';
import { QuickStartPath, DocScreenshot, RequestFlow, KeyBinding, EndpointMap, BudgetAndCredit, CreditLifecycle, AutoRoutingPath, AutoCandidateOrder, AutoFollowUps, ByokRequestPath, ByokMoney } from '@/app/components/guide-visuals';

const GITHUB_REPO = process.env.NEXT_PUBLIC_GITHUB_REPO ?? '';
const GITHUB_SHA = process.env.NEXT_PUBLIC_GITHUB_SHA ?? 'main';

interface PageProps {
  params: Promise<{ slug?: string[] }>;
}

function resolveFilePath(slug: string[]): string | undefined {
  const base = path.join(process.cwd(), 'content/docs');
  const candidates = [
    path.join(base, ...slug) + '.mdx',
    path.join(base, ...slug, 'index.mdx'),
  ];
  return candidates.find((p) => fs.existsSync(p));
}

export default async function Page(props: PageProps) {
  const params = await props.params;

  if (!params.slug || params.slug.length === 0) {
    notFound();
  }

  const slug = params.slug;
  const page = source.getPage(slug);

  if (!page) {
    notFound();
  }

  const filePath = resolveFilePath(slug ?? []);
  const rawContent = filePath ? fs.readFileSync(filePath, 'utf-8') : '';

  const repoFilePath = filePath
    ? 'tokamak-docs/' + path.relative(process.cwd(), filePath).split(path.sep).join('/')
    : undefined;

  const githubUrl =
    GITHUB_REPO && repoFilePath
      ? `https://github.com/${GITHUB_REPO}/blob/${GITHUB_SHA}/${repoFilePath}`
      : undefined;

  const rawUrl =
    GITHUB_REPO && repoFilePath
      ? `https://raw.githubusercontent.com/${GITHUB_REPO}/${GITHUB_SHA}/${repoFilePath}`
      : undefined;

  const Mdx = page.data.body;

  return (
    <DocsPage toc={page.data.toc} full={page.data.full} tableOfContent={{ style: 'clerk' }}>
      <DocsTitle>{page.data.title}</DocsTitle>
      <DocsDescription>{page.data.description}</DocsDescription>
      <DocActions content={rawContent} githubUrl={githubUrl} rawUrl={rawUrl} />
      <DocsBody>
        <Mdx components={{ ...defaultMdxComponents, QuickStartPath, DocScreenshot, RequestFlow, KeyBinding, EndpointMap, BudgetAndCredit, CreditLifecycle, AutoRoutingPath, AutoCandidateOrder, AutoFollowUps, ByokRequestPath, ByokMoney }} />
      </DocsBody>
    </DocsPage>
  );
}

export async function generateStaticParams() {
  return source
    .generateParams()
    .filter((param) => Array.isArray(param.slug) && param.slug.length > 0);
}

export async function generateMetadata(props: PageProps): Promise<Metadata> {
  const params = await props.params;
  if (!params.slug || params.slug.length === 0) {
    notFound();
  }

  const page = source.getPage(params.slug);

  if (!page) {
    notFound();
  }

  return {
    title: page.data.title,
    description: page.data.description,
  };
}
