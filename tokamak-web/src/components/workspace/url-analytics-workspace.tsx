import { useCallback, useMemo, type ReactNode } from "react";
import { useLocation, useNavigate } from "@tanstack/react-router";
import {
  AnalyticsWorkspace,
  type AnalyticsSource,
  type AnalyticsViewState,
  parseViewState,
  serializeViewState,
} from "@tokamak/analytics";
import { searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";

// UrlAnalyticsWorkspace renders the shared analytics workspace with its view
// state in the CURRENT route's URL. Keys the workspace does not own (a team
// id, a scope, the People expansion list) are carried along untouched, so a
// detail page keeps its context while the user changes range, tab or filter.
export function UrlAnalyticsWorkspace({ source, header, preserve = [], depth }: {
  source: AnalyticsSource;
  header?: ReactNode;
  /** Search keys outside the workspace's vocabulary to keep on every change. */
  preserve?: string[];
  depth?: "simple" | "advanced";
}) {
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const state = useMemo(() => parseViewState(search), [search]);
  const onStateChange = useCallback((patch: Partial<AnalyticsViewState>) => {
    const nextState: AnalyticsViewState = { ...state, ...patch, filters: patch.filters ?? state.filters };
    const next: Record<string, string> = { ...serializeViewState(nextState) };
    for (const key of preserve) {
      if (search[key]) next[key] = search[key];
    }
    void navigate({ to: location.pathname, search: tidySearch(next), replace: true });
  }, [state, preserve, search, navigate, location.pathname]);
  return <AnalyticsWorkspace source={source} state={state} onStateChange={onStateChange} header={header} depth={depth} />;
}
