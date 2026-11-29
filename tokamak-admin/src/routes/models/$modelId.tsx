import { createFileRoute } from "@tanstack/react-router";
import { ModelDetail } from "@/components/admin/models/model-detail";

// ?map=<discovered id>: opens the map-offering dialog on that row.
export const Route = createFileRoute("/models/$modelId")({
  validateSearch: (search: Record<string, unknown>): { map?: number } => {
    const map = Number(search.map);
    return { map: Number.isSafeInteger(map) && map > 0 ? map : undefined };
  },
  component: ModelDetailRoute,
});

function ModelDetailRoute() {
  const { modelId } = Route.useParams();
  const { map } = Route.useSearch();
  const id = Number(modelId);
  if (!Number.isSafeInteger(id) || id <= 0) {
    return <p className="text-sm text-muted-foreground">No model has the id {modelId}.</p>;
  }
  return <ModelDetail key={id} modelId={id} mapDiscoveredId={map} />;
}
