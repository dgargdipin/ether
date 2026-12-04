import { Children, Fragment, isValidElement, type ReactNode } from "react";

function flattenCards(children: ReactNode): ReactNode[] {
  const out: ReactNode[] = [];
  Children.forEach(children, (child) => {
    if (isValidElement<{ children?: ReactNode }>(child) && child.type === Fragment)
      out.push(...flattenCards(child.props.children));
    else out.push(child);
  });
  return out;
}

export function IntegrationGroup({
  title,
  children,
  footer,
  setting,
}: {
  title: string;
  children: ReactNode;
  footer?: ReactNode;
  /** Stable key a link elsewhere in the console can point at (`settingHref`). */
  setting?: string;
}) {
  const cards = flattenCards(children).filter(isValidElement);
  return (
    <section aria-label={title} data-setting={setting} className="space-y-3 pt-6 first:pt-0">
      <h2 className="text-sm font-semibold text-fg">{title}</h2>
      <ul className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
        {cards.map((child, index) => {
          const name = isValidElement<{ identity?: { name?: string } }>(child)
            ? child.props.identity?.name
            : undefined;
          return (
            <li
              key={isValidElement(child) ? (child.key ?? name ?? index) : index}
              aria-label={name}
              className="h-full"
            >
              {child}
            </li>
          );
        })}
      </ul>
      {footer}
    </section>
  );
}
