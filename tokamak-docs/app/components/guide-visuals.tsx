import { ArrowDown, ArrowRight, BarChart3, Building2, Check, Code2, CreditCard, Gauge, History, KeyRound, Layers, ListOrdered, LockKeyhole, MessageSquareText, Network, Pin, Plug, ReceiptText, RotateCcw, ScanSearch, Send, Server, ShieldAlert, Tags, Users } from 'lucide-react';
import Link from 'next/link';
import type { ReactNode } from 'react';

/** Server-rendered diagrams: readable without JavaScript and responsive at narrow widths. */
function Figure({ title, caption, children }: { title: string; caption: string; children: ReactNode }) {
  return <figure className="guide-figure not-prose" aria-label={title}>
    <div className="guide-figure-title">{title}</div>
    {children}
    <figcaption>{caption}</figcaption>
  </figure>;
}

function Node({ icon, title, children }: { icon: ReactNode; title: string; children: ReactNode }) {
  return <div className="guide-node"><span className="guide-icon" aria-hidden="true">{icon}</span><strong>{title}</strong><span>{children}</span></div>;
}

function Arrow() {
  return <span className="guide-arrow" aria-hidden="true"><ArrowRight className="guide-arrow-right" size={20} /><ArrowDown className="guide-arrow-down" size={20} /></span>;
}

export function QuickStartPath() {
  const steps = [
    { title: 'Choose an org', detail: 'Check your workspace', href: '#1-sign-in-and-choose-an-organization', icon: Building2 },
    { title: 'Create a key', detail: 'Confirm its payer', href: '#2-create-an-api-key', icon: KeyRound },
    { title: 'Connect', detail: 'Endpoint + model', href: '#3-check-the-endpoint-and-model', icon: Code2 },
    { title: 'Send a request', detail: 'Use your own client', href: '#4-make-a-request', icon: Send },
    { title: 'Check usage', detail: 'Find your request', href: '#5-confirm-what-happened', icon: BarChart3 },
  ];
  return <nav className="guide-path not-prose" aria-label="Quick start steps"><ol>{steps.map(({ title, detail, href, icon: Icon }, index) =>
    <li key={href}><a href={href}><span className="guide-step-number">{index + 1}</span><Icon size={21} aria-hidden="true" /><strong>{title}</strong><span>{detail}</span></a></li>
  )}</ol></nav>;
}

export function DocScreenshot({ src, alt, caption, width, height, compact = false }: { src: string; alt: string; caption: string; width: number; height: number; compact?: boolean }) {
  return <figure className={`guide-screenshot not-prose${compact ? ' guide-screenshot-compact' : ''}`}>
    <a href={src} target="_blank" rel="noreferrer" aria-label={`Open full-size screenshot: ${alt}`}>
      {/* Native images preserve public /docs paths in both server and static exports. */}
      {/* eslint-disable-next-line @next/next/no-img-element */}
      <img src={src} alt={alt} width={width} height={height} loading="lazy" decoding="async" />
    </a>
    <figcaption>{caption} <a href={src} target="_blank" rel="noreferrer">Open full size ↗</a></figcaption>
  </figure>;
}

export function RequestFlow() {
  return <Figure title="The path of a request" caption="The response returns through Tokamak to your client. Provider credentials stay on the server; usage becomes available in Analytics.">
    <div className="guide-flow">
      <Node icon={<Code2 />} title="Your application">Tokamak key + catalog model ID</Node><Arrow />
      <Node icon={<Network />} title="Tokamak">Authenticate, check limits and route</Node><Arrow />
      <Node icon={<Server />} title="Model provider">Run the requested model</Node>
    </div>
    <div className="guide-footnote"><CreditCard size={16} aria-hidden="true" />Credit admission also applies when billing is enforced.</div>
  </Figure>;
}

export function KeyBinding() {
  return <Figure title="A key keeps its original payer" caption="Switching the browser to another organization changes your workspace view. It does not move an existing key or its charges.">
    <div className="guide-flow">
      <Node icon={<KeyRound />} title="Your API key">Owned by your account</Node><Arrow />
      <Node icon={<Building2 />} title="Billing organization">Permanent payer for this key</Node><Arrow />
      <Node icon={<Users />} title="Optional team">Fixed request attribution within that organization</Node>
    </div>
    <div className="guide-footnote"><LockKeyhole size={16} aria-hidden="true" />A personal key stays private, even when requests are attributed to a team.</div>
  </Figure>;
}

export function EndpointMap() {
  return <Figure title="One gateway, two URL formats" caption="Local example only. Copy your deployment's gateway address from Setup guide.">
    <div className="guide-endpoints">
      <div><span>OpenAI-compatible SDK</span><code>http://localhost:8080<strong>/v1</strong></code><small>Use as the client's base URL</small></div>
      <div><span>Tokamak CLI login</span><code>http://localhost:8080</code><small>Use with tokamak auth --api-url</small></div>
    </div>
  </Figure>;
}

export function BudgetAndCredit() {
  return <Figure title="Budget capacity and wallet credit are separate checks" caption="A request must satisfy every applicable blocking budget and, when billing is enforced, credit admission. Other access and model checks still apply.">
    <div className="guide-checks">
      <div><Gauge aria-hidden="true" /><strong>Usage budget</strong><span>Does the policy allow more usage in this window?</span><small>A blocking limit can return <b>429</b>.</small></div>
      <span className="guide-plus" aria-hidden="true">+</span>
      <div><CreditCard aria-hidden="true" /><strong>Available credit</strong><span>Can the payer fund this request?</span><small>A credit refusal can return <b>402</b>.</small></div>
    </div>
    <div className="guide-footnote"><Check size={16} aria-hidden="true" />Buying credit does not increase a budget. Raising a budget does not add credit.</div>
  </Figure>;
}

export function CreditLifecycle() {
  return <Figure title="Credit during a paid request" caption="When billing is enforced, reservations reduce available credit while work is in progress. Settlement records the actual charge and releases the reservation.">
    <div className="guide-flow">
      <Node icon={<CreditCard />} title="Available credit">Funds the payer can use now</Node><Arrow />
      <Node icon={<LockKeyhole />} title="Reserve">Hold credit before execution</Node><Arrow />
      <Node icon={<Check />} title="Settle">Record the charge after execution</Node>
    </div>
    <div className="guide-equation">Available credit <span>=</span> Ledger balance <span>−</span> Reserved credit</div>
  </Figure>;
}

/** The five steps of an auto-routed request; `base` is the how-it-works page when linking from elsewhere. */
export function AutoRoutingPath({ base = '' }: { base?: string }) {
  const steps = [
    { title: 'Read the turns', detail: 'Only what the person wrote', anchor: '#1-read-the-human-turns', icon: MessageSquareText },
    { title: 'Classify', detail: 'One Jev call, up to three questions', anchor: '#2-classify-in-one-call', icon: ScanSearch },
    { title: 'Choose a tier', detail: 'The cheapest that answers well', anchor: '#3-choose-the-tier', icon: Layers },
    { title: 'Pick the model', detail: 'Strengths, API family, checks', anchor: '#4-pick-the-model', icon: ListOrdered },
    { title: 'Serve and record', detail: 'As if you had named it', anchor: '#5-serve-and-record', icon: ReceiptText },
  ];
  return <nav className="guide-path not-prose" aria-label="How tokamak/auto routes a request"><ol>{steps.map(({ title, detail, anchor, icon: Icon }, index) =>
    <li key={anchor}><Link href={`${base}${anchor}`}><span className="guide-step-number">{index + 1}</span><Icon size={21} aria-hidden="true" /><strong>{title}</strong><span>{detail}</span></Link></li>
  )}</ol></nav>;
}

export function AutoCandidateOrder() {
  return <Figure title="Which model of the tier is tried first" caption="Each group keeps the order the administrator listed. The first candidate that is servable, permitted and large enough for the request serves; if none in the tier can, the next stronger tier is tried.">
    <div className="guide-flow">
      <Node icon={<Tags />} title="Strong at the kind of work">Models marked for the classified kind, when its confidence reaches the floor</Node><Arrow />
      <Node icon={<Plug />} title="The request's API family">Anthropic models for Messages, OpenAI models for Responses, when the policy prefers it</Node><Arrow />
      <Node icon={<ListOrdered />} title="The tier's listed order">Everything else, as listed</Node>
    </div>
    <div className="guide-footnote"><Pin size={16} aria-hidden="true" />A long conversation can then stay on its previous model instead of moving to another model of the same or a cheaper tier.</div>
  </Figure>;
}

export function AutoFollowUps() {
  return <Figure title="What the router does with a follow-up" caption="Both settings are optional and off for existing policies. Either one also makes the classifier judge, on each follow-up, whether it corrects the previous answer.">
    <div className="guide-flow">
      <Node icon={<RotateCcw />} title="“That didn't work”">A correction starts one tier above the tier that gave the answer (escalate on correction)</Node>
      <Node icon={<Pin />} title="A long conversation">Past a size you set, a cheaper turn stays on the model that holds the prompt cache (stickiness)</Node>
    </div>
    <div className="guide-footnote"><History size={16} aria-hidden="true" />The router remembers each conversation's previous turn by the client's session id, or by its first message.</div>
  </Figure>;
}

/** Where a request goes when the organization has its own provider key. */
export function ByokRequestPath() {
  return <Figure title="A request when your organization has its own key" caption="Model ids stay Tokamak ids. The key serves only models its template mapping enabled; everything else is served by Tokamak as before.">
    <div className="guide-flow">
      <Node icon={<Send />} title="Your tool">Sends a Tokamak model id, such as anthropic/claude-sonnet-5</Node><Arrow />
      <Node icon={<KeyRound />} title="Your key">Serves it when an active key maps that model, at your internal price</Node><Arrow />
      <Node icon={<Server />} title="Tokamak capacity">Serves every other model, and a request your key failed, at list price</Node>
    </div>
    <div className="guide-footnote"><ShieldAlert size={16} aria-hidden="true" />With <b>Your key only</b>, a failed request is not retried on Tokamak: a rejected or disabled key answers 503 byok_key_unavailable, and other provider errors reach your tool as sent.</div>
  </Figure>;
}

/** The money rule: what each source costs in reports and what reaches the wallet. */
export function ByokMoney() {
  return <Figure title="Metered everywhere, charged only for Tokamak capacity" caption="Usage cost is what analytics, Insights and budgets count. Only the charged amount reaches your Tokamak credit, and only when billing is enforced on your deployment.">
    <div className="guide-checks guide-checks-3">
      <div><KeyRound aria-hidden="true" /><strong>Your key served it</strong><span>Usage cost at your internal price</span><small>Charged <b>$0</b>. Your provider bills you.</small></div>
      <div><RotateCcw aria-hidden="true" /><strong>Fallback</strong><span>Your key failed; Tokamak served it</span><small>Charged at list price.</small></div>
      <div><Server aria-hidden="true" /><strong>Tokamak served it</strong><span>A model your keys do not serve</span><small>Charged at list price.</small></div>
    </div>
    <div className="guide-footnote"><Check size={16} aria-hidden="true" />Your internal price never changes what Tokamak charges.</div>
  </Figure>;
}
