import type * as React from "react";
import { cva, type VariantProps } from "class-variance-authority";

import { cn } from "../lib/utils";

const containerVariants = cva("mx-auto w-full px-4 sm:px-6 lg:px-8", {
  variants: {
    size: {
      sm: "max-w-screen-sm" /* 640px  — narrow forms, blog text */,
      md: "max-w-screen-md" /* 768px  — focused content */,
      lg: "max-w-screen-lg" /* 1024px — typical app screens */,
      xl: "max-w-screen-xl" /* 1280px — dashboards */,
      "2xl": "max-w-screen-2xl" /* 1536px — wide dashboards */,
      "7xl": "max-w-7xl" /* 80rem  — the existing tokamak-web convention */,
      full: "max-w-full" /* no cap — full bleed inside the parent */,
    },
  },
  defaultVariants: {
    size: "7xl",
  },
});

interface ContainerProps
  extends React.ComponentProps<"div">,
    VariantProps<typeof containerVariants> {}

function Container({ className, size, ...props }: ContainerProps) {
  return (
    <div
      data-slot="container"
      className={cn(containerVariants({ size }), className)}
      {...props}
    />
  );
}

export { Container, containerVariants, type ContainerProps };
