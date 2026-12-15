import { Button } from "@braedonsaunders/appkit-ui";
import type { ComponentProps } from "react";

export function SelectionAction({
  menu,
  className,
  variant = "outline",
  ...props
}: ComponentProps<typeof Button> & { menu: boolean }) {
  return (
    <Button
      type="button"
      size="sm"
      variant={menu ? "ghost" : variant}
      role={menu ? "menuitem" : undefined}
      tabIndex={menu ? -1 : undefined}
      className={
        menu ? "h-auto min-h-8 w-full justify-start whitespace-normal px-2 text-start" : className
      }
      {...props}
    />
  );
}
