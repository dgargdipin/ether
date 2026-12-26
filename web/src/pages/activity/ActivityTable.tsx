import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@braedonsaunders/appkit-ui";
import { PagedTable, type PagedTableProps } from "../../components/PagedTable";
import { useMediaQuery } from "../../lib/hooks";

/** Keep the column headings and show an empty result as a plain table row on desktop, or a clean card on phones. */
export function ActivityTable<T>(props: PagedTableProps<T>) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  if (props.rows.length) return <PagedTable {...props} />;

  if (isPhone) {
    return (
      <div className="rounded-lg border border-border bg-surface px-4 py-8 text-center text-sm text-fg-muted shadow-sm hyphens-auto wrap-normal">
        {props.empty}
      </div>
    );
  }

  return (
    <Table>
      <TableHeader>
        <TableRow noAnimate>
          {props.columns.map((column) => (
            <TableHead
              key={column.key}
              align={column.align}
              className={column.align === "right" ? "text-right" : undefined}
            >
              {column.header}
            </TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>
        <TableRow noAnimate>
          <TableCell
            colSpan={props.columns.length}
            className="py-8 text-center text-sm text-fg-muted hyphens-auto wrap-normal"
          >
            {props.empty}
          </TableCell>
        </TableRow>
      </TableBody>
    </Table>
  );
}
