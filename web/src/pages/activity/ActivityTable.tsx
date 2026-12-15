import {
  PagedTable,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  type PagedTableProps,
} from "@braedonsaunders/appkit-ui";

/** Keep the column headings and show an empty result as a plain table row. */
export function ActivityTable<T>(props: PagedTableProps<T>) {
  if (props.rows.length) return <PagedTable {...props} />;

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
