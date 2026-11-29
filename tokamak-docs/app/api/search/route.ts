import { source } from '@/lib/source';
import { createFromSource } from 'fumadocs-core/search/server';

// force-static is required for Next.js static export (BUILD_MODE=export)
export const dynamic = 'force-static';
export const revalidate = false;

const search = createFromSource(source);

export const { staticGET: GET } = search;
