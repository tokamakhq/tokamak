import type { useRouter } from "@tanstack/react-router";
import { URL_PARAM, URL_PARAM_VALUE } from "@/constants";

/**
 * Opens the sign-in dialog over the current page by setting `?modal=login`.
 * The root layout renders the dialog; any `redirect` already on the URL is
 * kept so the visitor still lands where they were going.
 */
export function openLoginDialog(router: ReturnType<typeof useRouter>): void {
  const url = new URL(window.location.href);
  url.searchParams.set(URL_PARAM.MODAL, URL_PARAM_VALUE.LOGIN);
  router.navigate({ to: url.pathname + url.search });
}
