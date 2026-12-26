import { copyText } from "../../components/CopyButton";
import { useAsync, useMediaQuery } from "../../lib/hooks";
import { useUrlSearchDraft } from "../../lib/useUrlSearchDraft";
import {
  useEffect,
  useMemo,
  useRef,
  useState,
  isValidElement,
  type ReactElement,
  type ReactNode,
  createElement,
} from "react";
import { Link, useNavigate, useParams, useSearchParams, useLocation } from "react-router-dom";
import ReactMarkdown, { type Components } from "react-markdown";
import remarkGfm from "remark-gfm";
import { Button, Popover, buttonVariants, cn } from "@braedonsaunders/appkit-ui";
import { BookOpen, ChevronDown, Download, MoreHorizontal, Puzzle } from "lucide-react";
import { DomainPage } from "../../components/layout";
import { t } from "../../i18n";
import { usePageTitle } from "../../lib/document-title";
import { MenuItem } from "./MenuItem";
import OwnerApiReference, { downloadSpec, useOwnerApiSpec } from "./OwnerApiReference";
import reference from "./developer-reference.json";
import guides from "./reference-guides.json";
import "./reference.css";

const corpus = reference.map((section) => ({
  ...section,
  search: `${section.path}\n${section.code}`.toLowerCase(),
}));
function matches(path: string, _code: string, patterns: string[]) {
  return patterns.some((pattern) =>
    pattern.startsWith("@host:")
      ? (new RegExp(pattern.slice(6), "i").test(path.split("#")[1] ?? "") &&
          /host|contract|sdk/.test(path)) ||
        (pattern.startsWith("@host:") && path.includes("sdk/typescript/src/host.ts"))
      : path.startsWith(pattern),
  );
}
// Heading IDs share Markdown's source line positions, including duplicate titles.
function destination(text: string, prefix: string, fallback: string, terms: string[]) {
  const lower = text.toLowerCase();
  const hits = terms.map((term) => lower.indexOf(term)).filter((at) => at >= 0);
  const at = hits.length ? Math.min(...hits) : 0;
  let heading = fallback,
    anchor = prefix,
    offset = 0,
    fence = "";
  for (const [index, line] of text.split("\n").entries()) {
    if (offset > at) break;
    const marker = line.match(/^\s*(`{3,}|~{3,})/);
    if (marker) {
      if (!fence) fence = marker[1]![0]!;
      else if (marker[1]![0] === fence) fence = "";
    }
    const match = !fence && line.match(/^#{1,6}\s+(.+?)\s*#*$/);
    if (match) {
      heading = match[1]!;
      anchor = `${prefix}:heading:${index + 1}`;
    }
    offset += line.length + 1;
  }
  return { heading, anchor };
}
function snippet(text: string, terms: string[]) {
  const plain = text
    .replace(/^\s*(`{3,}|~{3,}).*$/gm, "")
    .replace(/!?(\[([^\]]+)\])\([^)]*\)/g, "$2")
    .replace(/^\s*#{1,6}\s+/gm, "")
    .replace(/`+/g, "")
    .replace(/\*\*|__/g, "")
    .replace(/\s+/g, " ")
    .trim();
  const lower = plain.toLowerCase();
  const hits = terms.map((term) => lower.indexOf(term)).filter((at) => at >= 0);
  const at = hits.length ? Math.min(...hits) : 0;
  let start = Math.max(0, at - 100),
    end = Math.min(plain.length, at + 380);
  // Keep complete whitespace-delimited words, including code identifiers.
  while (start > 0 && !/\s/.test(plain[start - 1]!)) start--;
  while (end < plain.length && !/\s/.test(plain[end]!)) end++;
  return `${start ? "… " : ""}${plain.slice(start, end).trim()}${end < plain.length ? " …" : ""}`;
}
function Highlight({ text, terms }: { text: string; terms: string[] }) {
  const escaped = terms.map((term) => term.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
  const parts = text.split(new RegExp(`(${escaped.join("|")})`, "gi"));
  return (
    <>
      {parts.map((part, i) =>
        terms.includes(part.toLowerCase()) ? (
          <mark key={i} className="rounded bg-amber-300/20 px-0.5 text-inherit font-semibold">
            {part}
          </mark>
        ) : (
          part
        ),
      )}
    </>
  );
}
function CodeBlock({ children, value }: { children: ReactNode; value: string }) {
  const [state, setState] = useState<"idle" | "done" | "error">("idle");
  return (
    <div className="reference-code">
      <pre>{children}</pre>
      <Button
        size="sm"
        variant="outline"
        onClick={() => {
          void copyText(value).then((ok) => setState(ok ? "done" : "error"));
        }}
      >
        {state === "done" ? t("Copied") : state === "error" ? t("Copy failed") : t("Copy")}
      </Button>
    </div>
  );
}
function AssistantCopy() {
  const [state, setState] = useState<"idle" | "done" | "error">("idle");
  const reference = useAsync(async (signal) => {
    const response = await fetch("/ether/plugins/reference/llms-full.txt", { signal });
    if (!response.ok || !response.headers.get("content-type")?.includes("text/plain")) {
      throw new Error("Reference unavailable");
    }
    return response.text();
  }, []);
  return (
    <Button
      size="sm"
      variant="outline"
      disabled={reference.loading}
      onClick={() => {
        if (reference.data === undefined) {
          void reference.reload();
          return;
        }
        void copyText(reference.data).then((ok) => setState(ok ? "done" : "error"));
      }}
    >
      {reference.error
        ? t("Retry")
        : state === "done"
          ? t("Copied")
          : state === "error"
            ? t("Copy failed")
            : t("Copy for your AI assistant")}
    </Button>
  );
}
function Markdown({ text, anchorPrefix }: { text: string; anchorPrefix: string }) {
  const headings = Object.fromEntries(
    [1, 2, 3, 4, 5, 6].map((level) => [
      `h${level}`,
      (({ node, children }) =>
        createElement(
          `h${Math.min(level + 1, 6)}`,
          {
            id: `${anchorPrefix}:heading:${node?.position?.start.line}`,
            className: "scroll-mt-4",
          },
          children,
        )) as Components["h1"],
    ]),
  ) as Components;
  return (
    <ReactMarkdown
      remarkPlugins={[remarkGfm]}
      components={{
        ...headings,
        a: ({ href, children }) =>
          href?.startsWith("/plugins/reference/") ? (
            <Link to={href}>{children}</Link>
          ) : (
            <a
              href={
                href?.startsWith("http") || href?.startsWith("#")
                  ? href
                  : `https://github.com/braedonsaunders/ether/tree/main/${href?.replace(/^(\.\.\/)+/, "") ?? ""}`
              }
            >
              {children}
            </a>
          ),
        pre: ({ children }) => {
          const value = isValidElement(children)
            ? String((children as ReactElement<{ children?: unknown }>).props.children ?? "")
            : String(children);
          return <CodeBlock value={value}>{children}</CodeBlock>;
        },
      }}
    >
      {text}
    </ReactMarkdown>
  );
}

function revealActiveTopic(nav: HTMLElement | null) {
  const active = nav?.querySelector('[aria-current="page"]');
  if (!nav || !active) return;

  const navTop = nav.getBoundingClientRect().top;
  const bounds = active.getBoundingClientRect();
  const itemTop = bounds.top - navTop;
  const height = nav.clientHeight;
  if (itemTop >= 0 && bounds.bottom - navTop <= height) return;

  const currentTop = nav.scrollTop;
  const centeredTop = Math.min(
    currentTop + itemTop - (height - bounds.height) / 2,
    nav.scrollHeight - height,
  );
  // Start at a whole topic or group label so the previous line stays out of view.
  let alignedTop = 0;
  for (const row of nav.querySelectorAll("p, a")) {
    const rowTop = currentTop + row.getBoundingClientRect().top - navTop;
    if (rowTop > centeredTop) break;
    alignedTop = rowTop;
  }
  nav.scrollTop = alignedTop;
}

export default function DeveloperReference() {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const navigate = useNavigate();
  const location = useLocation();
  const { topic = "getting-started" } = useParams();
  const ownerAPI = topic === "owner-api";
  const [actionsOpen, setActionsOpen] = useState(false);
  const spec = useOwnerApiSpec(ownerAPI);
  const [params, setParams] = useSearchParams();
  const [query, setQuery] = useUrlSearchDraft(
    params.get("q") ?? "",
    (value, options) => setParams(value ? { q: value } : {}, options),
    150,
  );
  const [topicsOpen, setTopicsOpen] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const topics = useRef<HTMLElement>(null);
  const article = useRef<HTMLElement>(null);
  const guide = guides.find((g) => g.id === topic);
  usePageTitle([
    t("Plugins"),
    t("Developer reference"),
    ownerAPI ? t("Owner API docs") : guide?.title,
  ]);
  const terms = query.toLowerCase().trim().split(/\s+/).filter(Boolean);
  const results = useMemo(
    () =>
      terms.length
        ? [
            ...guides
              .filter((g) =>
                terms.every((term) => `${g.title} ${g.body}`.toLowerCase().includes(term)),
              )
              .map((g) => ({
                path: g.title,
                code: g.body,
                topic: g.id,
                topicTitle: g.title,
                ...destination(g.body, `guide:${g.id}`, g.title, terms),
              })),
            ...corpus
              .filter((s) => terms.every((term) => s.search.includes(term)))
              .map((s) => {
                const owner = guides.find((g) => matches(s.path, s.code, g.patterns))!;
                const label = s.path.split("#")[1] ?? s.path.split("/").at(-1) ?? s.path;
                return {
                  ...s,
                  topic: owner.id,
                  topicTitle: owner.title,
                  ...(s.path.endsWith(".md") && owner.id !== "all-contract"
                    ? destination(s.code, s.path, label, terms)
                    : { heading: label, anchor: s.path }),
                };
              }),
          ]
        : [],
    [query],
  ); // Local immutable corpus; no server or indexer calls.
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (
        ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") ||
        (e.key === "/" &&
          !(
            e.target instanceof HTMLInputElement ||
            e.target instanceof HTMLTextAreaElement ||
            (e.target instanceof HTMLElement && e.target.isContentEditable)
          ))
      ) {
        e.preventDefault();
        e.stopImmediatePropagation();
        input.current?.focus();
        input.current?.select();
      }
      if (e.key === "Escape" && document.activeElement === input.current) {
        setQuery("", true);
        input.current?.blur();
      }
    };
    window.addEventListener("keydown", key, true);
    return () => window.removeEventListener("keydown", key, true);
  }, [setQuery]);
  useEffect(() => {
    revealActiveTopic(topics.current);
    if (article.current) article.current.scrollTop = 0;
  }, [topic]);
  useEffect(() => {
    if (!location.hash) return;
    let id: string;
    try {
      id = decodeURIComponent(location.hash.slice(1));
    } catch {
      return;
    }
    const target = document.getElementById(id);
    if (target instanceof HTMLDetailsElement) target.open = true;
    const details = target?.closest("details");
    if (details) details.open = true;
    target?.scrollIntoView({ block: "start" });
  }, [topic, location.hash, query]);
  const sections = guide ? corpus.filter((s) => matches(s.path, s.code, guide.patterns)) : [];
  return (
    <DomainPage
      title={t("Developer reference")}
      base="/plugins"
      fit
      className="gap-4"
      actions={
        <>
          <AssistantCopy />
          <Popover
            open={actionsOpen}
            onOpenChange={setActionsOpen}
            align="end"
            className="w-56 p-1"
            trigger={
              <Button
                variant="ghost"
                size="sm"
                className="max-md:size-10"
                aria-label={t("More actions")}
                aria-haspopup="menu"
                aria-expanded={actionsOpen}
                onClick={() => setActionsOpen((open) => !open)}
              >
                <MoreHorizontal size={16} />
              </Button>
            }
          >
            <div role="menu" aria-label={t("More actions")}>
              {ownerAPI ? (
                <MenuItem
                  icon={<Download size={14} />}
                  label={t("Download OpenAPI file")}
                  disabled={!spec.data}
                  onClick={() => {
                    if (spec.data) downloadSpec(spec.data);
                    setActionsOpen(false);
                  }}
                />
              ) : (
                <MenuItem
                  icon={<BookOpen size={14} />}
                  label={t("Owner API docs")}
                  onClick={() => {
                    setActionsOpen(false);
                    void navigate("/plugins/reference/owner-api");
                  }}
                />
              )}
              {isPhone ? (
                <MenuItem
                  icon={<Puzzle size={14} />}
                  label={t("Plugins")}
                  onClick={() => {
                    setActionsOpen(false);
                    void navigate("/plugins/installed");
                  }}
                />
              ) : null}
            </div>
          </Popover>
          {!isPhone ? (
            <Link
              className={buttonVariants({ variant: "outline", size: "sm" })}
              to="/plugins/installed"
            >
              {t("Plugins")}
            </Link>
          ) : null}
        </>
      }
    >
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-3">
        <input
          ref={input}
          type="search"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          aria-label={t("Search API reference")}
          aria-keyshortcuts="Meta+K Control+K /"
          placeholder={t("Search API reference")}
          className="h-9 w-full min-w-0 max-w-md rounded-md border border-border bg-surface px-3 text-sm"
        />
      </div>
      <div className="grid flex-1 gap-4 lg:min-h-0 lg:grid-cols-[15rem_minmax(0,1fr)] lg:gap-6">
        <div className="lg:hidden">
          <Button
            type="button"
            variant="outline"
            size="sm"
            aria-expanded={topicsOpen}
            onClick={() => setTopicsOpen((open) => !open)}
            className="w-full justify-between"
          >
            <span className="min-w-0 truncate">
              {t("Topics")}
              {ownerAPI || guide ? ` · ${ownerAPI ? t("Owner API docs") : guide?.title}` : ""}
            </span>
            <ChevronDown
              size={15}
              aria-hidden
              className={cn("shrink-0 transition-transform", topicsOpen && "rotate-180")}
            />
          </Button>
        </div>
        <nav
          ref={topics}
          aria-label={t("Topics")}
          className={cn(
            "space-y-4 scroll-py-2 lg:block lg:overflow-y-auto lg:border-0 lg:bg-transparent lg:p-0 lg:pb-16 lg:pr-2",
            topicsOpen ? "block rounded-xl border border-border bg-surface p-3" : "hidden",
          )}
        >
          {[...new Set(guides.map((g) => g.group))].map((group) => (
            <div key={group}>
              <p className="mb-2 px-3 text-xs font-semibold text-fg-muted">{group}</p>
              {guides
                .filter((g) => g.group === group)
                .map((g) => (
                  <Link
                    key={g.id}
                    to={`/plugins/reference/${g.id}`}
                    onClick={() => setTopicsOpen(false)}
                    aria-current={topic === g.id ? "page" : undefined}
                    className={`block rounded-md px-3 py-1.5 text-sm hover:bg-surface max-lg:py-2.5 ${topic === g.id ? "bg-surface font-semibold text-accent" : "text-fg-muted"}`}
                  >
                    {g.title}
                  </Link>
                ))}
              {group === "SDKs & examples" ? (
                <Link
                  to="/plugins/reference/owner-api"
                  onClick={() => setTopicsOpen(false)}
                  aria-current={ownerAPI ? "page" : undefined}
                  className={`block rounded-md px-3 py-1.5 text-sm hover:bg-surface max-lg:py-2.5 ${ownerAPI ? "bg-surface font-semibold text-accent" : "text-fg-muted"}`}
                >
                  {t("Owner API docs")}
                </Link>
              ) : null}
            </div>
          ))}
        </nav>
        <article
          ref={article}
          className="dev-reference min-w-0 space-y-6 pb-4 lg:overflow-y-auto lg:pr-2"
          lang={ownerAPI ? undefined : "en"}
        >
          {ownerAPI ? (
            <OwnerApiReference query={query} spec={spec} />
          ) : terms.length ? (
            <>
              <h2>
                {t("Search results")} <span className="text-fg-muted">({results.length})</span>
              </h2>
              {results.length === 0 ? <p>{t("No results")}</p> : null}
              {results.slice(0, 100).map((s) => {
                return (
                  <section key={s.path} className="rounded-xl border border-border p-4">
                    <Link
                      className="break-all font-medium text-accent"
                      to={`/plugins/reference/${s.topic}#${encodeURIComponent(s.anchor)}`}
                    >
                      {s.topicTitle} › {s.heading}
                    </Link>
                    <p className="mt-3 whitespace-pre-wrap break-words text-sm text-fg-muted">
                      <Highlight text={snippet(s.code, terms)} terms={terms} />
                    </p>
                  </section>
                );
              })}
              {results.length > 100 ? <p>{t("Refine your search")}</p> : null}
            </>
          ) : guide ? (
            <>
              <h2 id={`guide:${guide.id}`} className="scroll-mt-4">
                {guide.title}
              </h2>
              <Markdown text={guide.body} anchorPrefix={`guide:${guide.id}`} />
              {sections.map((s) =>
                s.path.endsWith(".md") && guide.id !== "all-contract" ? (
                  <section key={s.path} id={s.path} className="scroll-mt-4">
                    <h3 className="break-all">{s.path}</h3>
                    <Markdown text={s.code} anchorPrefix={s.path} />
                  </section>
                ) : (
                  <details
                    key={s.path}
                    id={s.path}
                    className="scroll-mt-4 rounded-xl border border-border p-4"
                  >
                    <summary className="cursor-pointer break-all font-mono text-xs">
                      {s.path}
                    </summary>
                    <div className="mt-3">
                      <CodeBlock value={s.code}>
                        <code>{s.code}</code>
                      </CodeBlock>
                    </div>
                  </details>
                ),
              )}
            </>
          ) : (
            <>
              <h2>{t("No results")}</h2>
              <Link to="/plugins/reference/getting-started">{t("Reference")}</Link>
            </>
          )}
        </article>
      </div>
    </DomainPage>
  );
}
