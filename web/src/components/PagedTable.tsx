import {
  Button,
  Input,
  PagedTable as AppKitPagedTable,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  cn,
  type PagedColumn as AppKitPagedColumn,
  type PagedSortValue,
  type PagedTableLabels,
  type PagedTableProps as AppKitPagedTableProps,
  type PagedTableSort,
} from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowUp, ArrowDownUp } from "lucide-react";
import { useMemo, useState, type KeyboardEvent, type ReactNode } from "react";
import { t } from "../i18n";
import { pagedTableLabels } from "../i18n/appkit-labels";
import { useLocale } from "../i18n/react";
import { useMediaQuery } from "../lib/hooks";
import { ToolbarPicker } from "./ToolbarPicker";

export type { PagedSortValue, PagedTableLabels, PagedTableSort };

export interface PagedColumn<T> extends AppKitPagedColumn<T> {
  /** Optional placement hint when rendered as a stacked card on narrow screens. */
  mobileRole?: "primary" | "badge" | "meta" | "hide";
  /** Plain label for mobile metadata rows when `header` is an icon or blank. */
  mobileLabel?: string;
}

export interface PagedTableProps<T> extends Omit<AppKitPagedTableProps<T>, "columns"> {
  columns: PagedColumn<T>[];
  /** Custom stacked row renderer on narrow screens (< 768px). */
  renderMobileRow?: (row: T, index: number) => ReactNode;
  /** Controls beside the stacked row, outside its interactive surface. */
  mobileRowLeading?: (row: T) => ReactNode;
  mobileRowPressed?: (row: T) => boolean | undefined;
  /** Controlled search query when a parent phone toolbar owns search. */
  searchQuery?: string;
  /** Controlled sort state when a parent phone filter sheet owns sorting. */
  sort?: PagedTableSort | null;
  /** Called when sort changes in controlled mode. */
  onSortChange?: (next: PagedTableSort | null) => void;
  /** Hide the built-in mobile search/sort bar when the parent renders a single-row toolbar. */
  hideMobileControls?: boolean;
}

function compareValues(a: PagedSortValue, b: PagedSortValue): number {
  const aBlank = a == null || a === "";
  const bBlank = b == null || b === "";
  if (aBlank || bBlank) return aBlank && bBlank ? 0 : aBlank ? 1 : -1;
  if (a instanceof Date && b instanceof Date) return a.getTime() - b.getTime();
  if (typeof a === "number" && typeof b === "number") return a - b;
  return String(a).localeCompare(String(b), undefined, { numeric: true, sensitivity: "base" });
}

function isEmptyCell(value: ReactNode): boolean {
  return value === null || value === undefined || value === false || value === "";
}

function columnLabel<T>(column: PagedColumn<T>): ReactNode {
  if (column.mobileLabel) return column.mobileLabel;
  return column.header;
}

function DefaultStackedRow<T>({
  row,
  columns,
  onRowClick,
  rowClassName,
  pressed,
}: {
  row: T;
  columns: PagedColumn<T>[];
  onRowClick?: (row: T) => void;
  rowClassName?: (row: T) => string | undefined;
  pressed?: boolean;
}) {
  const visible = columns.filter((col) => col.mobileRole !== "hide");
  const primary = visible.find((col) => col.mobileRole === "primary") ?? visible[0];
  const badge = visible.find((col) => col !== primary && col.mobileRole === "badge");
  const rest = visible.filter((col) => col !== primary && col !== badge);
  const badgeValue = badge ? badge.cell(row) : null;

  const metaItems = rest
    .map((col) => ({ col, value: col.cell(row) }))
    .filter(({ value }) => !isEmptyCell(value));

  const handleKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (!onRowClick) return;
    if (event.key !== "Enter" && event.key !== " ") return;
    if (
      event.target !== event.currentTarget &&
      (event.target as Element).closest("a, button, input, select, textarea")
    ) {
      return;
    }
    event.preventDefault();
    onRowClick(row);
  };

  return (
    <div
      role={onRowClick ? "button" : undefined}
      aria-pressed={pressed}
      tabIndex={onRowClick ? 0 : undefined}
      onClick={onRowClick ? () => onRowClick(row) : undefined}
      onKeyDown={onRowClick ? handleKeyDown : undefined}
      className={cn(
        "min-w-0 flex-1 space-y-2 px-3.5 py-3 text-sm transition-colors",
        onRowClick &&
          "cursor-pointer hover:bg-surface-hover active:bg-bg-subtle focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50",
        rowClassName?.(row),
      )}
    >
      {primary ? (
        <div className="flex min-w-0 flex-wrap items-start justify-between gap-x-2.5 gap-y-1.5">
          <div className="min-w-[min(100%,11rem)] flex-1 break-words font-medium text-fg">
            {primary.cell(row)}
          </div>
          {!isEmptyCell(badgeValue) ? (
            <div className="max-w-full shrink-0">{badgeValue}</div>
          ) : null}
        </div>
      ) : null}
      {metaItems.length > 0 ? (
        <dl className="space-y-1.5">
          {metaItems.map(({ col, value }) => {
            const label = columnLabel(col);
            const hasLabel = !isEmptyCell(label);
            return (
              <div
                key={col.key}
                className={cn(
                  "flex min-w-0 items-baseline gap-3",
                  hasLabel ? "justify-between" : "justify-start",
                )}
              >
                {hasLabel ? <dt className="shrink-0 text-xs text-fg-muted">{label}</dt> : null}
                <dd
                  className={cn(
                    "min-w-0 break-words text-xs text-fg",
                    hasLabel && "text-right",
                    col.align === "right" && "tabular-nums",
                  )}
                >
                  {value}
                </dd>
              </div>
            );
          })}
        </dl>
      ) : null}
    </div>
  );
}

/**
 * Responsive drop-in replacement for AppKit's PagedTable: renders the desktop
 * table unchanged at >= 768px and switches to stacked rows on narrow screens
 * (< 768px) with one DOM item per entity.
 */
export function PagedTable<T>(props: PagedTableProps<T>) {
  const { locale } = useLocale();
  const isPhone = useMediaQuery("(max-width: 767px)");
  const {
    rows,
    columns,
    pageSize = 10,
    searchable = false,
    empty,
    rowKey,
    rowClassName,
    defaultSort,
    onRowClick,
    labels: labelOverrides,
    renderMobileRow,
    mobileRowLeading,
    mobileRowPressed,
    searchQuery,
    sort: controlledSort,
    onSortChange,
    hideMobileControls = false,
  } = props;

  const labels = useMemo(
    () => ({ ...pagedTableLabels(), ...labelOverrides }),
    [labelOverrides, locale],
  );
  const [internalQuery, setInternalQuery] = useState("");
  const [page, setPage] = useState(0);
  const [internalSort, setInternalSort] = useState<PagedTableSort | null>(defaultSort ?? null);
  const query = searchQuery ?? internalQuery;
  const sort = controlledSort !== undefined ? controlledSort : internalSort;
  const updateSort = (updater: (current: PagedTableSort | null) => PagedTableSort | null) => {
    const next = updater(sort);
    if (controlledSort === undefined) setInternalSort(next);
    onSortChange?.(next);
  };

  const sortableColumns = useMemo(() => columns.filter((col) => Boolean(col.sortValue)), [columns]);

  const filtered = useMemo(() => {
    const normalized = query.trim().toLocaleLowerCase();
    if (!normalized) return rows;
    return rows.filter((row) =>
      columns.some((col) => col.search?.(row).toLocaleLowerCase().includes(normalized)),
    );
  }, [columns, query, rows]);

  const ordered = useMemo(() => {
    const read = sort ? columns.find((col) => col.key === sort.key)?.sortValue : undefined;
    if (!read || !sort) return filtered;
    const direction = sort.dir === "asc" ? 1 : -1;
    return [...filtered].sort((a, b) => compareValues(read(a), read(b)) * direction);
  }, [columns, filtered, sort]);

  if (!isPhone) {
    return (
      <AppKitPagedTable
        rows={rows}
        columns={columns}
        pageSize={pageSize}
        searchable={searchable}
        empty={empty}
        rowKey={rowKey}
        rowClassName={rowClassName}
        defaultSort={defaultSort}
        onRowClick={onRowClick}
        labels={labelOverrides}
      />
    );
  }

  if (rows.length === 0) return <>{empty}</>;

  const boundedPageSize = Math.max(1, Math.trunc(pageSize));
  const pageCount = Math.max(1, Math.ceil(ordered.length / boundedPageSize));
  const clamped = Math.min(page, pageCount - 1);
  const start = clamped * boundedPageSize;
  const visible = ordered.slice(start, start + boundedPageSize);

  const sortOptions = sortableColumns.map((col) => ({
    value: col.key,
    label: typeof col.header === "string" ? col.header : (col.mobileLabel ?? col.key),
  }));

  const showControls = !hideMobileControls && (searchable || sortOptions.length > 0);

  return (
    <div className="space-y-3">
      {showControls ? (
        <div className="paged-table-mobile-controls flex flex-wrap items-center gap-2">
          {searchable && searchQuery === undefined ? (
            <Input
              type="search"
              aria-label={labels.searchLabel}
              value={query}
              onChange={(event) => {
                setInternalQuery(event.target.value);
                setPage(0);
              }}
              placeholder={labels.searchPlaceholder}
              className="min-w-[12rem] flex-1"
            />
          ) : null}
          {sortOptions.length > 0 ? (
            <div className="flex shrink-0 items-center gap-1">
              <ToolbarPicker
                ariaLabel={t("Sort by")}
                value={sort?.key ?? sortOptions[0]!.value}
                options={sortOptions}
                onChange={(key) => {
                  updateSort((current) =>
                    current?.key === key
                      ? { key, dir: current.dir === "asc" ? "desc" : "asc" }
                      : { key, dir: "asc" },
                  );
                  setPage(0);
                }}
                trigger={
                  <span className="inline-flex min-w-0 items-center gap-1.5">
                    <ArrowDownUp size={14} className="shrink-0 text-fg-muted" aria-hidden />
                    <span className="truncate">
                      {sortOptions.find((o) => o.value === sort?.key)?.label ?? t("Sort by")}
                    </span>
                  </span>
                }
                className="max-w-[11rem]"
              />
              {sort ? (
                <Button
                  type="button"
                  variant="outline"
                  size="icon"
                  className="size-10 shrink-0"
                  aria-label={t("Order")}
                  onClick={() => {
                    updateSort((current) =>
                      current
                        ? { key: current.key, dir: current.dir === "asc" ? "desc" : "asc" }
                        : null,
                    );
                    setPage(0);
                  }}
                >
                  {sort.dir === "asc" ? <ArrowUp size={15} /> : <ArrowDown size={15} />}
                </Button>
              ) : null}
            </div>
          ) : null}
        </div>
      ) : null}

      <div className="divide-y divide-border overflow-hidden rounded-lg border border-border bg-surface shadow-sm">
        {visible.length === 0 ? (
          <div className="px-4 py-8 text-center text-sm text-fg-muted">
            {labels.noResults?.(query.trim())}
          </div>
        ) : (
          visible.map((row, index) => (
            <div
              key={rowKey(row, start + index)}
              className={mobileRowLeading ? "flex items-center" : undefined}
            >
              {mobileRowLeading?.(row)}
              {renderMobileRow ? (
                renderMobileRow(row, start + index)
              ) : (
                <DefaultStackedRow
                  row={row}
                  columns={columns}
                  onRowClick={onRowClick}
                  rowClassName={rowClassName}
                  pressed={mobileRowPressed?.(row)}
                />
              )}
            </div>
          ))
        )}
      </div>

      {ordered.length > boundedPageSize ? (
        <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
          <span>
            {labels.showing?.(
              start + 1,
              Math.min(start + boundedPageSize, ordered.length),
              ordered.length,
            )}
          </span>
          <div className="flex items-center gap-1.5">
            <Button
              variant="outline"
              size="sm"
              disabled={clamped === 0}
              onClick={() => setPage(clamped - 1)}
            >
              {labels.prev}
            </Button>
            <span className="tabular-nums">{labels.pageOf?.(clamped + 1, pageCount)}</span>
            <Button
              variant="outline"
              size="sm"
              disabled={clamped >= pageCount - 1}
              onClick={() => setPage(clamped + 1)}
            >
              {labels.next}
            </Button>
          </div>
        </div>
      ) : null}
    </div>
  );
}

/**
 * Simple responsive table for non-paginated tables: renders an AppKit Table at
 * >= 768px and stacked entity rows at < 768px.
 */
export function ResponsiveTable<T>({
  rows,
  columns,
  rowKey,
  onRowClick,
  rowClassName,
  empty,
  ariaLabel,
  containerClassName,
  tableClassName,
  renderMobileRow,
}: {
  rows: T[];
  columns: PagedColumn<T>[];
  rowKey: (row: T, index: number) => string;
  onRowClick?: (row: T) => void;
  rowClassName?: (row: T) => string | undefined;
  empty?: ReactNode;
  ariaLabel?: string;
  containerClassName?: string;
  tableClassName?: string;
  renderMobileRow?: (row: T, index: number) => ReactNode;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  if (rows.length === 0 && empty !== undefined) return <>{empty}</>;

  if (isPhone) {
    return (
      <div
        role="region"
        aria-label={ariaLabel}
        className={cn(
          "divide-y divide-border overflow-hidden rounded-lg border border-border bg-surface shadow-sm",
          containerClassName,
        )}
      >
        {rows.map((row, index) => (
          <div key={rowKey(row, index)}>
            {renderMobileRow ? (
              renderMobileRow(row, index)
            ) : (
              <DefaultStackedRow
                row={row}
                columns={columns}
                onRowClick={onRowClick}
                rowClassName={rowClassName}
              />
            )}
          </div>
        ))}
      </div>
    );
  }

  return (
    <Table
      aria-label={ariaLabel}
      containerClassName={containerClassName}
      className={tableClassName}
    >
      <TableHeader>
        <TableRow noAnimate>
          {columns.map((column) => (
            <TableHead
              key={column.key}
              className={column.align === "right" ? "text-right" : undefined}
            >
              {column.header}
            </TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map((row, index) => (
          <TableRow
            key={rowKey(row, index)}
            onClick={onRowClick ? () => onRowClick(row) : undefined}
            className={cn(onRowClick && "cursor-pointer", rowClassName?.(row))}
          >
            {columns.map((column) => (
              <TableCell
                key={column.key}
                className={column.align === "right" ? "text-right tabular-nums" : undefined}
              >
                {column.cell(row)}
              </TableCell>
            ))}
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}
