import type * as React from "react";

import {
  Card,
  CardAction,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "./card";

interface SectionCardProps extends Omit<React.ComponentProps<"div">, "title"> {
  title?: React.ReactNode;
  description?: React.ReactNode;
  actions?: React.ReactNode;
}

function SectionCard({
  title,
  description,
  actions,
  className,
  children,
  ...props
}: SectionCardProps) {
  const hasHeader = title != null || description != null || actions != null;

  return (
    <Card data-slot="section-card" className={className} {...props}>
      {hasHeader && (
        <CardHeader>
          {title != null && (
            <CardTitle className="text-base">{title}</CardTitle>
          )}
          {description != null && (
            <CardDescription>{description}</CardDescription>
          )}
          {actions != null && <CardAction>{actions}</CardAction>}
        </CardHeader>
      )}
      <CardContent>{children}</CardContent>
    </Card>
  );
}

export { SectionCard, type SectionCardProps };
