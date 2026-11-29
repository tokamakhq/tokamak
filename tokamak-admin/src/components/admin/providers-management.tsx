import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import {
  Plus,
  ArrowLeft,
  Check,
  ChevronRight,
  Database,
  Trash2,
  Copy,
  Loader2,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  Search,
  Power,
  PowerOff,
} from "lucide-react";
import { Button, Checkbox, PageHeader, toast } from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@tokamak/ui";
import {
  DropDrawer,
  DropDrawerContent,
  DropDrawerItem,
  DropDrawerTrigger,
} from "@interfaces/ui/dropdrawer";
import { providerManagementService, providerModelService } from "@/services/admin-service";
import { ApiError } from "@/lib/api-client";
import {
  EXA_MODES,
  MAX_FETCH_CHARACTERS_RANGE,
  MAX_RESULTS_RANGE,
  WEB_SEARCH_CATEGORY,
  WEB_SEARCH_VENDORS,
  baseUrlForVendorChange,
  categoryLabel,
  compactMetadata,
  defaultWebSearchForm,
  isWebSearchVendor,
  mergeMetadata,
  summarizeWebSearchProvider,
  validateWebSearchForm,
  webSearchFormFromMetadata,
  webSearchMetadataFromForm,
  webSearchVendorOption,
  type ExaMode,
  type WebSearchFormErrors,
  type WebSearchFormFields,
} from "./web-search-provider";

const PROVIDER_TYPES = [
  { value: "openai", label: "OpenAI" },
  { value: "anthropic", label: "Anthropic" },
  { value: "google", label: "Google" },
  { value: "azure", label: "Azure" },
  { value: "openrouter", label: "OpenRouter" },
  { value: "ollama", label: "Ollama" },
  { value: "local", label: "Local" },
  { value: "docling", label: "Docling" },
  { value: "jev", label: "Jev (TypeSafe)" },
  { value: "custom", label: "Custom" },
];

// The list filter also offers the web search types so admins can find them.
const FILTER_PROVIDER_TYPES = [
  ...PROVIDER_TYPES,
  ...WEB_SEARCH_VENDORS.map(({ value, label }) => ({ value, label })),
];

const CATEGORIES = [
  { value: "llm", label: "LLM" },
  { value: "ocr", label: "OCR" },
  { value: "embedding", label: "Embedding" },
  { value: WEB_SEARCH_CATEGORY, label: "Web Search" },
];

// Category-specific metadata keys — must match backend provider metadata keys
// in services/internal/domain/model/provider.go.
const METADATA_KEY_EMBEDDING_MODEL = "model";
const METADATA_KEY_EMBEDDING_DIMENSION = "dimension";

interface ProviderFormData {
  name: string;
  vendor: string;
  category: string;
  base_url: string;
  endpoints: string;
  api_key: string;
  description: string;
  active: boolean;
  auto_enable_new_models: boolean;
  embedding_model: string;
  embedding_dimension: string;
  web_search: WebSearchFormFields;
}

const defaultFormData: ProviderFormData = {
  name: "",
  vendor: "",
  category: "llm",
  base_url: "",
  endpoints: "",
  api_key: "",
  description: "",
  active: true,
  auto_enable_new_models: false,
  embedding_model: "",
  embedding_dimension: "",
  web_search: defaultWebSearchForm(),
};

function errorMessage(err: unknown, fallback: string): string {
  if (err instanceof ApiError && err.message && err.message !== "Unknown error") {
    return err.message;
  }
  return fallback;
}

function parseEndpointsInput(input: string): Endpoint[] {
  if (!input.trim()) {
    return [];
  }
  try {
    const parsed = JSON.parse(input);
    if (Array.isArray(parsed)) {
      return parsed;
    }
    return [{ url: input }];
  } catch {
    return input
      .split(/[\n,]/)
      .map((url) => url.trim())
      .filter((url) => url)
      .map((url) => ({ url }));
  }
}

const BADGE_CLASS = "px-2 py-0.5 text-xs rounded-full";
const NEUTRAL_BADGE_CLASS = `${BADGE_CLASS} bg-muted text-muted-foreground`;
const DEFAULT_BADGE_CLASS = `${BADGE_CLASS} bg-amber-100 text-amber-800 dark:bg-amber-900/20 dark:text-amber-300`;

function renderWebSearchBadges(provider: Provider) {
  const summary = summarizeWebSearchProvider(provider);
  return (
    <>
      {summary.typeLabel && <span className={NEUTRAL_BADGE_CLASS}>{summary.typeLabel}</span>}
      {summary.mode && <span className={NEUTRAL_BADGE_CLASS}>Mode: {summary.mode}</span>}
      {summary.defaultSearch && <span className={DEFAULT_BADGE_CLASS}>Default search</span>}
      {summary.defaultFetch && <span className={DEFAULT_BADGE_CLASS}>Default fetch</span>}
    </>
  );
}

function FieldError({ message }: { message?: string }) {
  if (!message) return null;
  return <p className="text-xs text-destructive">{message}</p>;
}

function getPreviewSelectionId(model: ProviderModelPreview): string {
  return model.provider_original_model_id || model.model_public_id;
}

export function ProvidersManagement() {
  const [providers, setProviders] = useState<Provider[]>([]);
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [searchQuery, setSearchQuery] = useState("");
  const [typeFilter, setTypeFilter] = useState<string>("");
  const [statusFilter, setStatusFilter] = useState<"all" | "active" | "inactive">("all");
  const [syncingProvider, setSyncingProvider] = useState<string | null>(null);
  const [copiedId, setCopiedId] = useState<string | null>(null);

  // Expandable per-provider model list. Models are fetched lazily on first
  // expand and cached by provider id so re-collapsing/expanding is instant.
  const [expandedProviderIds, setExpandedProviderIds] = useState<Set<string>>(
    new Set(),
  );
  const [providerModelsById, setProviderModelsById] = useState<
    Record<string, ProviderModel[]>
  >({});
  const [loadingModelsForId, setLoadingModelsForId] = useState<Set<string>>(
    new Set(),
  );
  const [modelsErrorById, setModelsErrorById] = useState<Record<string, string>>(
    {},
  );

  // Dialog states
  const [createDialogOpen, setCreateDialogOpen] = useState(false);
  const [editDialogOpen, setEditDialogOpen] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [syncDialogOpen, setSyncDialogOpen] = useState(false);
  const [providerToEdit, setProviderToEdit] = useState<Provider | null>(null);
  const [providerToDelete, setProviderToDelete] = useState<Provider | null>(null);
  const [providerToSync, setProviderToSync] = useState<Provider | null>(null);
  const [deleteConfirmText, setDeleteConfirmText] = useState("");

  // Form state
  const [formData, setFormData] = useState<ProviderFormData>(defaultFormData);
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [previewModels, setPreviewModels] = useState<ProviderModelPreview[]>([]);
  const [selectedPreviewModelIds, setSelectedPreviewModelIds] = useState<Set<string>>(
    new Set(),
  );
  const [previewSearchQuery, setPreviewSearchQuery] = useState("");
  const [previewHasScanned, setPreviewHasScanned] = useState(false);
  const [previewSignature, setPreviewSignature] = useState("");
  const [isPreviewLoading, setIsPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);

  useEffect(() => {
    loadProviders();
  }, []);

  async function loadProviders() {
    try {
      setIsLoading(true);
      setError(null);
      const response = await providerManagementService.listProviders();
      setProviders(response.data || []);
    } catch (err) {
      console.error("Failed to load providers:", err);
      setError("Failed to load providers");
    } finally {
      setIsLoading(false);
    }
  }

  async function toggleProviderModels(provider: Provider) {
    const isExpanded = expandedProviderIds.has(provider.id);
    setExpandedProviderIds((prev) => {
      const next = new Set(prev);
      if (isExpanded) {
        next.delete(provider.id);
      } else {
        next.add(provider.id);
      }
      return next;
    });

    if (isExpanded || providerModelsById[provider.id] || loadingModelsForId.has(provider.id)) {
      return;
    }

    setLoadingModelsForId((prev) => new Set(prev).add(provider.id));
    setModelsErrorById((prev) => {
      const { [provider.id]: _removed, ...rest } = prev;
      return rest;
    });
    try {
      const response = await providerModelService.listProviderModels({
        provider_id: provider.id,
        limit: 500,
      });
      setProviderModelsById((prev) => ({ ...prev, [provider.id]: response.data || [] }));
    } catch (err) {
      console.error("Failed to load provider models:", err);
      setModelsErrorById((prev) => ({ ...prev, [provider.id]: "Failed to load models" }));
    } finally {
      setLoadingModelsForId((prev) => {
        const next = new Set(prev);
        next.delete(provider.id);
        return next;
      });
    }
  }

  function resetPreviewState() {
    setPreviewModels([]);
    setSelectedPreviewModelIds(new Set());
    setPreviewSearchQuery("");
    setPreviewHasScanned(false);
    setPreviewSignature("");
    setPreviewError(null);
    setIsPreviewLoading(false);
  }

  function buildProviderPayload(): Parameters<
    typeof providerManagementService.createProvider
  >[0] {
    const endpoints = parseEndpointsInput(formData.endpoints);
    const payload: Parameters<typeof providerManagementService.createProvider>[0] = {
      name: formData.name,
      vendor: formData.vendor,
      category: formData.category || undefined,
      active: formData.active,
    };

    if (formData.base_url) {
      payload.base_url = formData.base_url;
    }
    if (endpoints.length > 0) {
      payload.endpoints = endpoints;
    }
    if (formData.api_key) {
      payload.api_key = formData.api_key;
    }

    const metadata: Record<string, string> = {};
    if (formData.description) {
      metadata.description = formData.description;
    }
    if (formData.category === "embedding") {
      if (formData.embedding_model) {
        metadata[METADATA_KEY_EMBEDDING_MODEL] = formData.embedding_model;
      }
      if (formData.embedding_dimension) {
        metadata[METADATA_KEY_EMBEDDING_DIMENSION] = formData.embedding_dimension;
      }
    }
    if (formData.category === WEB_SEARCH_CATEGORY) {
      Object.assign(
        metadata,
        compactMetadata(webSearchMetadataFromForm(formData.web_search, formData.vendor)),
      );
    }
    if (Object.keys(metadata).length > 0) {
      payload.metadata = metadata;
    }

    return payload;
  }

  function buildProviderPreviewSignature() {
    return JSON.stringify(buildProviderPayload());
  }

  async function handlePreviewProviderModels() {
    if (!formData.name || !formData.vendor) return;

    try {
      setIsPreviewLoading(true);
      setPreviewError(null);
      const signature = buildProviderPreviewSignature();
      const response = await providerManagementService.previewProviderModels(
        buildProviderPayload(),
      );
      const models = response.data || [];
      setPreviewModels(models);
      setSelectedPreviewModelIds(new Set(models.map(getPreviewSelectionId)));
      setPreviewHasScanned(true);
      setPreviewSignature(signature);
    } catch (err) {
      console.error("Failed to preview provider models:", err);
      setPreviewError("Failed to scan provider models");
      setPreviewHasScanned(false);
    } finally {
      setIsPreviewLoading(false);
    }
  }

  async function loadExistingProviderModelPreview(provider: Provider) {
    try {
      setIsPreviewLoading(true);
      setPreviewError(null);
      const response =
        await providerManagementService.previewExistingProviderModels(provider.id);
      const models = response.data || [];
      setPreviewModels(models);
      setSelectedPreviewModelIds(
        new Set(models.filter((model) => !model.already_synced).map(getPreviewSelectionId)),
      );
      setPreviewHasScanned(true);
      setPreviewSignature(provider.id);
    } catch (err) {
      console.error("Failed to preview provider models:", err);
      setPreviewError("Failed to scan provider models");
      setPreviewHasScanned(false);
    } finally {
      setIsPreviewLoading(false);
    }
  }

  function togglePreviewModel(model: ProviderModelPreview) {
    const id = getPreviewSelectionId(model);
    const next = new Set(selectedPreviewModelIds);
    if (next.has(id)) {
      next.delete(id);
    } else {
      next.add(id);
    }
    setSelectedPreviewModelIds(next);
  }

  function selectAllPreviewModels(models: ProviderModelPreview[] = previewModels) {
    setSelectedPreviewModelIds(new Set(models.map(getPreviewSelectionId)));
  }

  function deselectAllPreviewModels() {
    setSelectedPreviewModelIds(new Set());
  }

  async function handleSync() {
    if (!providerToSync) return;
    if (!previewHasScanned) {
      toast.error("Scan provider models before syncing");
      return;
    }

    try {
      setSyncingProvider(providerToSync.id);
      const result = await providerManagementService.syncProviderModels(
        providerToSync.id,
        {
          auto_enable_new_models: formData.auto_enable_new_models,
          selected_model_ids: Array.from(selectedPreviewModelIds),
        },
      );
      setSyncDialogOpen(false);
      setProviderToSync(null);
      resetPreviewState();
      setFormData({ ...formData, auto_enable_new_models: false });
      toast.success(`Successfully synced ${result.synced_models_count} models`);
      await loadProviders();
    } catch (err) {
      console.error("Failed to sync provider:", err);
      toast.error("Failed to sync provider models");
    } finally {
      setSyncingProvider(null);
    }
  }

  async function handleToggleActive(provider: Provider) {
    try {
      await providerManagementService.updateProvider(provider.id, {
        active: !provider.active,
      });
      toast.success(
        provider.active ? "Provider deactivated" : "Provider activated",
      );
      await loadProviders();
    } catch (err) {
      console.error("Failed to toggle provider status:", err);
      toast.error("Failed to update provider status");
    }
  }

  async function handleDelete() {
    if (!providerToDelete || deleteConfirmText !== "Approved") return;

    try {
      setIsSubmitting(true);
      await providerManagementService.deleteProvider(providerToDelete.id);
      setDeleteDialogOpen(false);
      setProviderToDelete(null);
      setDeleteConfirmText("");
      toast.success("Provider deleted");
      await loadProviders();
    } catch (err) {
      console.error("Failed to delete provider:", err);
      toast.error("Failed to delete provider");
    } finally {
      setIsSubmitting(false);
    }
  }

  // Returns false (and toasts the first problem) when the web search fields
  // are invalid; always true for other categories.
  function checkWebSearchForm(): boolean {
    if (formData.category !== WEB_SEARCH_CATEGORY) return true;
    const firstError = Object.values(webSearchErrors)[0];
    if (firstError) {
      toast.error(firstError);
      return false;
    }
    return true;
  }

  async function handleCreate() {
    if (!formData.name || !formData.vendor) return;
    if (!checkWebSearchForm()) return;
    if (formData.category === "llm" && !previewHasScanned) {
      toast.error("Scan provider models before adding this provider");
      return;
    }
    if (
      formData.category === "llm" &&
      previewSignature !== buildProviderPreviewSignature()
    ) {
      toast.error(
        "Provider configuration changed. Scan models again before adding.",
      );
      return;
    }

    try {
      setIsSubmitting(true);

      const createData = buildProviderPayload();
      if (formData.category === "llm") {
        createData.auto_enable_new_models = formData.auto_enable_new_models;
        createData.selected_model_ids = Array.from(selectedPreviewModelIds);
      }

      await providerManagementService.createProvider(createData);
      setCreateDialogOpen(false);
      resetForm();
      resetPreviewState();
      toast.success("Provider created");
      await loadProviders();
    } catch (err) {
      console.error("Failed to create provider:", err);
      toast.error(errorMessage(err, "Failed to create provider"));
    } finally {
      setIsSubmitting(false);
    }
  }

  async function handleUpdate() {
    if (!providerToEdit || !formData.name) return;
    if (!checkWebSearchForm()) return;

    try {
      setIsSubmitting(true);

      // Parse endpoints - supports JSON array, newline-separated, or comma-separated
      let endpoints: Endpoint[] | undefined;
      if (formData.endpoints.trim()) {
        try {
          const parsed = JSON.parse(formData.endpoints);
          if (Array.isArray(parsed)) {
            endpoints = parsed;
          } else {
            endpoints = [{ url: formData.endpoints }];
          }
        } catch {
          endpoints = formData.endpoints
            .split(/[\n,]/)
            .map((url) => url.trim())
            .filter((url) => url)
            .map((url) => ({ url }));
        }
      }

      const updateData: Record<string, unknown> = {
        name: formData.name,
        vendor: formData.vendor,
        category: formData.category || undefined,
        active: formData.active,
      };

      if (formData.base_url) {
        updateData.base_url = formData.base_url;
      }
      if (endpoints && endpoints.length > 0) {
        updateData.endpoints = endpoints;
      }
      if (formData.api_key) {
        updateData.api_key = formData.api_key;
      }
      // Build metadata object with optional fields
      const metadata: Record<string, string> = {};
      if (formData.description) {
        metadata.description = formData.description;
      }
      if (formData.category === "embedding") {
        if (formData.embedding_model) {
          metadata[METADATA_KEY_EMBEDDING_MODEL] = formData.embedding_model;
        }
        if (formData.embedding_dimension) {
          metadata[METADATA_KEY_EMBEDDING_DIMENSION] = formData.embedding_dimension;
        }
      }
      if (formData.category === WEB_SEARCH_CATEGORY) {
        // The backend replaces metadata wholesale, so merge onto what is
        // stored to keep keys this form does not manage. Blank values (an
        // unchecked default flag, a cleared description) are dropped by the
        // backend, which removes those keys.
        updateData.metadata = mergeMetadata(providerToEdit.metadata, {
          description: formData.description,
          ...webSearchMetadataFromForm(formData.web_search, formData.vendor),
        });
      } else if (Object.keys(metadata).length > 0) {
        updateData.metadata = metadata;
      }

      await providerManagementService.updateProvider(
        providerToEdit.id,
        updateData as Parameters<typeof providerManagementService.updateProvider>[1]
      );
      setEditDialogOpen(false);
      setProviderToEdit(null);
      resetForm();
      toast.success("Provider updated");
      await loadProviders();
    } catch (err) {
      console.error("Failed to update provider:", err);
      toast.error(errorMessage(err, "Failed to update provider"));
    } finally {
      setIsSubmitting(false);
    }
  }

  function resetForm() {
    setFormData(defaultFormData);
  }

  function openEditDialog(provider: Provider) {
    setProviderToEdit(provider);
    const metadata = provider.metadata as Record<string, string> | undefined;
    setFormData({
      name: provider.name,
      vendor: provider.vendor,
      category: provider.category || "llm",
      base_url: provider.base_url || "",
      endpoints: provider.endpoints
        ? provider.endpoints.map((e) => e.url).join("\n")
        : "",
      api_key: "",
      description: metadata?.description || "",
      active: provider.active,
      auto_enable_new_models: false,
      embedding_model: metadata?.[METADATA_KEY_EMBEDDING_MODEL] || "",
      embedding_dimension: metadata?.[METADATA_KEY_EMBEDDING_DIMENSION] || "",
      web_search: webSearchFormFromMetadata(provider.metadata, provider.vendor),
    });
    resetPreviewState();
    setEditDialogOpen(true);
  }

  function openSyncDialog(provider: Provider) {
    resetPreviewState();
    setProviderToSync(provider);
    setFormData({ ...formData, auto_enable_new_models: false });
    setSyncDialogOpen(true);
    void loadExistingProviderModelPreview(provider);
  }

  function copyToClipboard(text: string) {
    navigator.clipboard.writeText(text);
    setCopiedId(text);
    setTimeout(() => setCopiedId(null), 2000);
  }

  // Filter providers
  const filteredProviders = providers.filter((p) => {
    const matchesSearch =
      p.name?.toLowerCase().includes(searchQuery.toLowerCase()) ||
      p.vendor?.toLowerCase().includes(searchQuery.toLowerCase());
    const matchesType = !typeFilter || p.vendor?.toLowerCase() === typeFilter.toLowerCase();
    const matchesStatus =
      statusFilter === "all" ||
      (statusFilter === "active" && p.active) ||
      (statusFilter === "inactive" && !p.active);

    return matchesSearch && matchesType && matchesStatus;
  });
  const filteredPreviewModels = previewModels.filter((model) => {
    const query = previewSearchQuery.toLowerCase();
    if (!query) return true;
    return (
      model.model_public_id.toLowerCase().includes(query) ||
      model.provider_original_model_id.toLowerCase().includes(query) ||
      model.model_display_name.toLowerCase().includes(query) ||
      model.category.toLowerCase().includes(query)
    );
  });
  const selectedPreviewCount = selectedPreviewModelIds.size;
  const createPreviewIsCurrent =
    formData.category !== "llm" ||
    (previewHasScanned && previewSignature === buildProviderPreviewSignature());
  const isWebSearchForm = formData.category === WEB_SEARCH_CATEGORY;
  const webSearchErrors: WebSearchFormErrors = isWebSearchForm
    ? validateWebSearchForm(formData.web_search, formData.vendor)
    : {};

  function updateWebSearch(patch: Partial<WebSearchFormFields>) {
    setFormData((prev) => ({ ...prev, web_search: { ...prev.web_search, ...patch } }));
  }

  function handleCategoryChange(category: string) {
    setFormData((prev) => {
      if (category === WEB_SEARCH_CATEGORY) {
        const vendor = isWebSearchVendor(prev.vendor) ? prev.vendor : "";
        return {
          ...prev,
          category,
          vendor,
          base_url: vendor ? baseUrlForVendorChange(prev.base_url, vendor) : prev.base_url,
        };
      }
      if (prev.category === WEB_SEARCH_CATEGORY) {
        // Leaving web search: drop the web search type and its default URL so
        // the normal vendor field starts clean.
        return {
          ...prev,
          category,
          vendor: isWebSearchVendor(prev.vendor) ? "" : prev.vendor,
          base_url: baseUrlForVendorChange(prev.base_url, ""),
        };
      }
      return { ...prev, category };
    });
  }

  function handleWebSearchVendorChange(vendor: string) {
    setFormData((prev) => ({
      ...prev,
      vendor,
      base_url: baseUrlForVendorChange(prev.base_url, vendor),
      // New providers pick up the type's capability default (Serper starts
      // with fetch off); an existing provider keeps its stored settings.
      web_search: editDialogOpen
        ? prev.web_search
        : {
            ...prev.web_search,
            supportsFetch: defaultWebSearchForm(vendor).supportsFetch,
          },
    }));
  }

  const canSubmitProvider =
    Boolean(formData.name && formData.vendor) &&
    !isSubmitting &&
    (editDialogOpen || formData.category !== "llm" || createPreviewIsCurrent);

  const renderModelPreviewPicker = (mode: "create" | "sync") => (
    <div className="grid gap-3 rounded-lg border p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <p className="text-sm font-medium">Provider Models</p>
          <p className="text-xs text-muted-foreground">
            {previewHasScanned
              ? `${selectedPreviewCount} selected from ${previewModels.length} discovered`
              : "Scan the provider before syncing models."}
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          {mode === "create" && (!formData.name || !formData.vendor) && (
            <p className="text-xs text-muted-foreground">
              Enter a Name and Vendor to scan this provider's models. For an LLM
              provider you must scan before it can be added.
            </p>
          )}
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={
              mode === "create"
                ? handlePreviewProviderModels
                : () => providerToSync && loadExistingProviderModelPreview(providerToSync)
            }
            disabled={
              isPreviewLoading ||
              (mode === "create" && (!formData.name || !formData.vendor))
            }
          >
            {isPreviewLoading ? (
              <Loader2 className="w-4 h-4 animate-spin mr-2" />
            ) : (
              <RefreshCw className="w-4 h-4 mr-2" />
            )}
            Scan
          </Button>
          {previewModels.length > 0 && (
            <>
              <Button
                type="button"
                size="sm"
                variant="ghost"
                onClick={() => selectAllPreviewModels(filteredPreviewModels)}
              >
                Select Visible
              </Button>
              <Button
                type="button"
                size="sm"
                variant="ghost"
                onClick={deselectAllPreviewModels}
              >
                Select None
              </Button>
            </>
          )}
        </div>
      </div>

      {previewError && (
        <div className="rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-sm text-destructive">
          {previewError}
        </div>
      )}

      <div className="flex items-center gap-2">
        <Checkbox
          id={`auto_enable_${mode}`}
          checked={formData.auto_enable_new_models}
          onCheckedChange={(checked: boolean | "indeterminate") =>
            setFormData({
              ...formData,
              auto_enable_new_models: checked === true,
            })
          }
        />
        <label htmlFor={`auto_enable_${mode}`} className="text-sm">
          Show selected new models
        </label>
      </div>

      {previewModels.length > 0 && (
        <>
          <div className="relative">
            <Search className="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-muted-foreground" />
            <Input
              value={previewSearchQuery}
              onChange={(event) => setPreviewSearchQuery(event.target.value)}
              placeholder="Filter discovered models"
              className="pl-9"
            />
          </div>
          <div className="max-h-64 overflow-y-auto rounded-md border">
            {filteredPreviewModels.length === 0 ? (
              <div className="p-4 text-sm text-muted-foreground">
                No discovered models match the filter.
              </div>
            ) : (
              filteredPreviewModels.map((model) => {
                const selectionId = getPreviewSelectionId(model);
                const checked = selectedPreviewModelIds.has(selectionId);
                return (
                  <div
                    key={`${model.provider_original_model_id}-${model.model_public_id}`}
                    role="button"
                    tabIndex={0}
                    onClick={() => togglePreviewModel(model)}
                    onKeyDown={(event) => {
                      if (event.key === "Enter" || event.key === " ") {
                        event.preventDefault();
                        togglePreviewModel(model);
                      }
                    }}
                    className="flex w-full items-start gap-3 border-b px-3 py-2 text-left last:border-b-0 hover:bg-muted/50"
                  >
                    <Checkbox checked={checked} className="mt-1" />
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <code className="break-all text-xs">
                          {model.model_public_id}
                        </code>
                        {model.already_synced && (
                          <span className="rounded-full bg-muted px-2 py-0.5 text-[11px] text-muted-foreground">
                            {model.active ? "Synced active" : "Synced inactive"}
                          </span>
                        )}
                        {model.supports_images && (
                          <span className="rounded-full bg-blue-100 px-2 py-0.5 text-[11px] text-blue-700 dark:bg-blue-900/20 dark:text-blue-300">
                            Vision
                          </span>
                        )}
                      </div>
                      {model.model_display_name &&
                        model.model_display_name !== model.model_public_id && (
                          <p className="mt-0.5 truncate text-xs text-muted-foreground">
                            {model.model_display_name}
                          </p>
                        )}
                      <p className="mt-0.5 truncate text-xs text-muted-foreground">
                        Upstream: {model.provider_original_model_id}
                      </p>
                    </div>
                  </div>
                );
              })
            )}
          </div>
        </>
      )}
    </div>
  );

  if (isLoading) {
    return (
      <div className="flex items-center justify-center min-h-[400px]">
        <div className="text-center">
          <Loader2 className="w-8 h-8 animate-spin mx-auto mb-4 text-primary" />
          <p className="text-sm text-muted-foreground">Loading providers...</p>
        </div>
      </div>
    );
  }

  if (error) {
    return (
      <div className="rounded-lg border border-destructive/50 bg-destructive/10 p-6">
        <h3 className="text-lg font-semibold text-destructive mb-2">Error</h3>
        <p className="text-sm text-muted-foreground">{error}</p>
        <Button onClick={loadProviders} variant="outline" className="mt-4">
          Retry
        </Button>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <div className="flex items-center gap-4">
        <Link to="/models">
          <Button variant="ghost" size="sm">
            <ArrowLeft className="w-4 h-4 mr-2" />
            Back to Models
          </Button>
        </Link>
      </div>

      <PageHeader
        title="Model Providers"
        description="Manage model providers and their configurations. Adding, disabling or re-enabling a provider can take up to 30 seconds to reach every API server."
        actions={
          <Button
            onClick={() => {
              resetForm();
              resetPreviewState();
              setCreateDialogOpen(true);
            }}
          >
            <Plus className="w-4 h-4 mr-2" />
            Add Provider
          </Button>
        }
      />

      {/* Filters */}
      <div className="flex flex-wrap items-center gap-4">
        <div className="relative flex-1 min-w-[200px] max-w-sm">
          <Search className="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-muted-foreground" />
          <Input
            placeholder="Search providers..."
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
            className="pl-9"
          />
        </div>

        <select
          value={typeFilter}
          onChange={(e) => setTypeFilter(e.target.value)}
          className="flex h-10 rounded-md border border-input bg-background px-3 py-2 text-sm"
        >
          <option value="">All Types</option>
          {FILTER_PROVIDER_TYPES.map((type) => (
            <option key={type.value} value={type.value}>
              {type.label}
            </option>
          ))}
        </select>

        <div className="flex items-center gap-2 border rounded-md p-1">
          <Button
            variant={statusFilter === "all" ? "secondary" : "ghost"}
            size="sm"
            onClick={() => setStatusFilter("all")}
          >
            All
          </Button>
          <Button
            variant={statusFilter === "active" ? "secondary" : "ghost"}
            size="sm"
            onClick={() => setStatusFilter("active")}
          >
            Active
          </Button>
          <Button
            variant={statusFilter === "inactive" ? "secondary" : "ghost"}
            size="sm"
            onClick={() => setStatusFilter("inactive")}
          >
            Inactive
          </Button>
        </div>

        <Button variant="outline" onClick={loadProviders}>
          <RefreshCw className="w-4 h-4 mr-2" />
          Refresh
        </Button>

        {(searchQuery || typeFilter || statusFilter !== "all") && (
          <Button
            variant="ghost"
            size="sm"
            onClick={() => {
              setSearchQuery("");
              setTypeFilter("");
              setStatusFilter("all");
            }}
          >
            Clear Filters
          </Button>
        )}
      </div>

      <div className="text-sm text-muted-foreground">
        Showing {filteredProviders.length} of {providers.length} providers
      </div>

      {/* Provider Grid */}
      <div className="grid gap-4">
        {filteredProviders.length === 0 ? (
          <div className="text-center py-12 text-muted-foreground border rounded-lg">
            {searchQuery || typeFilter || statusFilter !== "all"
              ? "No providers match your filters"
              : "No providers configured"}
          </div>
        ) : (
          filteredProviders.map((provider) => (
            <div
              key={provider.id}
              className="bg-card rounded-lg border p-6 hover:shadow-sm transition-shadow"
            >
              <div className="flex items-start justify-between">
                <div className="flex items-start gap-4">
                  <div className="bg-purple-100 dark:bg-purple-900/20 p-3 rounded-lg">
                    <Database className="w-6 h-6 text-purple-600" />
                  </div>
                  <div>
                    <div className="flex items-center gap-2 flex-wrap">
                      <h3 className="text-lg font-semibold">{provider.name}</h3>
                      <span
                        className={`px-2 py-0.5 text-xs rounded-full ${
                          provider.active
                            ? "bg-green-100 text-green-700 dark:bg-green-900/20 dark:text-green-400"
                            : "bg-gray-100 text-gray-600 dark:bg-gray-800 dark:text-gray-400"
                        }`}
                      >
                        {provider.active ? "Active" : "Inactive"}
                      </span>
                      {provider.category && (
                        <span className="px-2 py-0.5 text-xs rounded-full bg-blue-100 text-blue-700 dark:bg-blue-900/20 dark:text-blue-400">
                          {categoryLabel(provider.category)}
                        </span>
                      )}
                      {provider.category === WEB_SEARCH_CATEGORY &&
                        renderWebSearchBadges(provider)}
                    </div>
                    <p className="text-sm text-muted-foreground mt-1">
                      Vendor: {provider.vendor}
                    </p>
                    <div className="flex items-center gap-2 mt-1">
                      <span className="text-xs text-muted-foreground font-mono">
                        ID: {provider.id}
                      </span>
                      <button
                        onClick={() => copyToClipboard(provider.id)}
                        className="p-0.5 hover:bg-accent rounded transition-colors"
                        title="Copy ID"
                      >
                        {copiedId === provider.id ? (
                          <Check className="w-3 h-3 text-green-500" />
                        ) : (
                          <Copy className="w-3 h-3 text-muted-foreground" />
                        )}
                      </button>
                    </div>
                    {provider.endpoints && provider.endpoints.length > 0 && (
                      <p className="text-xs text-muted-foreground mt-1">
                        Endpoints: {provider.endpoints.slice(0, 3).map((e) => e.url).join(", ")}
                        {provider.endpoints.length > 3 && ` +${provider.endpoints.length - 3} more`}
                      </p>
                    )}
                    {provider.model_count !== undefined &&
                      provider.category !== WEB_SEARCH_CATEGORY && (
                      <button
                        type="button"
                        onClick={() => toggleProviderModels(provider)}
                        className="flex items-center gap-1 text-sm text-muted-foreground mt-1 hover:text-foreground transition-colors"
                      >
                        <ChevronRight
                          className={`w-3.5 h-3.5 transition-transform ${
                            expandedProviderIds.has(provider.id) ? "rotate-90" : ""
                          }`}
                        />
                        <span>
                          Models: {provider.model_active_count || 0} active / {provider.model_count} total
                        </span>
                      </button>
                    )}
                    {provider.updated_at && (
                      <p className="text-xs text-muted-foreground mt-1">
                        Updated: {new Date(provider.updated_at).toLocaleDateString()}
                      </p>
                    )}
                  </div>
                </div>
                <div className="flex items-center gap-2">
                  {provider.category !== WEB_SEARCH_CATEGORY && (
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => openSyncDialog(provider)}
                      disabled={syncingProvider === provider.id}
                    >
                      {syncingProvider === provider.id ? (
                        <Loader2 className="w-4 h-4 animate-spin" />
                      ) : (
                        <RefreshCw className="w-4 h-4" />
                      )}
                      <span className="ml-2">Sync</span>
                    </Button>
                  )}
                  <DropDrawer>
                    <DropDrawerTrigger asChild>
                      <Button variant="ghost" size="sm">
                        <MoreHorizontal className="w-4 h-4" />
                      </Button>
                    </DropDrawerTrigger>
                    <DropDrawerContent className="w-48">
                      <DropDrawerItem onClick={() => openEditDialog(provider)}>
                        <div className="flex gap-2 items-center">
                          <Pencil className="w-4 h-4" />
                          <span>Edit</span>
                        </div>
                      </DropDrawerItem>
                      <DropDrawerItem onClick={() => handleToggleActive(provider)}>
                        <div className="flex gap-2 items-center">
                          {provider.active ? (
                            <PowerOff className="w-4 h-4" />
                          ) : (
                            <Power className="w-4 h-4" />
                          )}
                          <span>{provider.active ? "Deactivate" : "Activate"}</span>
                        </div>
                      </DropDrawerItem>
                      <DropDrawerItem
                        variant="destructive"
                        onClick={() => {
                          setProviderToDelete(provider);
                          setDeleteConfirmText("");
                          setDeleteDialogOpen(true);
                        }}
                      >
                        <div className="flex gap-2 items-center">
                          <Trash2 className="w-4 h-4" />
                          <span>Delete</span>
                        </div>
                      </DropDrawerItem>
                    </DropDrawerContent>
                  </DropDrawer>
                </div>
              </div>

              {expandedProviderIds.has(provider.id) &&
                provider.category !== WEB_SEARCH_CATEGORY && (
                <div className="mt-4 pt-4 border-t">
                  {loadingModelsForId.has(provider.id) ? (
                    <div className="flex items-center gap-2 text-sm text-muted-foreground py-2">
                      <Loader2 className="w-4 h-4 animate-spin" />
                      Loading models...
                    </div>
                  ) : modelsErrorById[provider.id] ? (
                    <p className="text-sm text-destructive py-2">
                      {modelsErrorById[provider.id]}
                    </p>
                  ) : (providerModelsById[provider.id]?.length || 0) === 0 ? (
                    <p className="text-sm text-muted-foreground py-2">
                      No models for this provider yet.
                    </p>
                  ) : (
                    <ul className="space-y-1.5">
                      {providerModelsById[provider.id]!.map((model) => (
                        <li
                          key={model.id}
                          className="flex items-center justify-between gap-2 text-sm px-3 py-1.5 rounded-md bg-muted/50"
                        >
                          <div className="flex items-center gap-2 min-w-0">
                            <span className="truncate">{model.model_display_name}</span>
                            <span className="text-xs text-muted-foreground font-mono truncate">
                              {model.provider_original_model_id}
                            </span>
                          </div>
                          <span
                            className={`shrink-0 px-2 py-0.5 text-xs rounded-full ${
                              model.active
                                ? "bg-green-100 text-green-700 dark:bg-green-900/20 dark:text-green-400"
                                : "bg-gray-100 text-gray-600 dark:bg-gray-800 dark:text-gray-400"
                            }`}
                          >
                            {model.active ? "Active" : "Inactive"}
                          </span>
                        </li>
                      ))}
                    </ul>
                  )}
                </div>
              )}
            </div>
          ))
        )}
      </div>

      {/* Create/Edit Provider Dialog */}
      <Dialog
        open={createDialogOpen || editDialogOpen}
        onOpenChange={(open: boolean) => {
          if (!open) {
            setCreateDialogOpen(false);
            setEditDialogOpen(false);
            setProviderToEdit(null);
            resetForm();
            resetPreviewState();
          }
        }}
      >
        <DialogContent className="sm:max-w-[700px] max-h-[90vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>
              {editDialogOpen ? "Edit Provider" : "Add Provider"}
            </DialogTitle>
            <DialogDescription>
              {editDialogOpen
                ? "Update the provider configuration."
                : "Add a new model provider to your configuration."}
            </DialogDescription>
          </DialogHeader>
          <div className="grid gap-4 py-4">
            <div className="grid gap-2">
              <label className="text-sm font-medium">Provider Name</label>
              <Input
                value={formData.name}
                onChange={(e) =>
                  setFormData({ ...formData, name: e.target.value })
                }
                placeholder="Remote Provider"
              />
            </div>

            {isWebSearchForm ? (
            <div className="grid gap-2">
              <label htmlFor="web_search_vendor" className="text-sm font-medium">
                Type <span className="text-destructive">*</span>
              </label>
              <select
                id="web_search_vendor"
                value={formData.vendor}
                onChange={(e) => handleWebSearchVendorChange(e.target.value)}
                className="flex h-10 w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
              >
                <option value="" disabled>
                  Select a web search provider
                </option>
                {WEB_SEARCH_VENDORS.map((option) => (
                  <option key={option.value} value={option.value}>
                    {option.label}
                  </option>
                ))}
              </select>
              <FieldError message={formData.vendor ? webSearchErrors.vendor : undefined} />
            </div>
            ) : (
            <div className="grid gap-2">
              <label className="text-sm font-medium">
                Vendor <span className="text-destructive">*</span>
              </label>
              <Input
                value={formData.vendor}
                onChange={(e) =>
                  setFormData({ ...formData, vendor: e.target.value })
                }
                placeholder="custom"
              />
              <p className="text-xs text-muted-foreground">
                Required. Use <code>custom</code> for a self-hosted OpenAI-compatible
                endpoint. Known values (openai, anthropic, google, mistral, groq,
                cohere, ollama, openrouter, …) select vendor-specific handling;
                anything else is treated as <code>custom</code>. Use{" "}
                <code>jev</code> for TypeSafe&apos;s Jev System One API
                (base URL <code>https://api.typesafe.ai/v1</code>); its models are
                served on <code>POST /v1/systemone</code>, not the chat dialects.
              </p>
            </div>
            )}

            <div className="grid gap-2">
              <label className="text-sm font-medium">Category</label>
              <select
                value={formData.category}
                onChange={(e) => handleCategoryChange(e.target.value)}
                className="flex h-10 w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
              >
                {CATEGORIES.map((cat) => (
                  <option key={cat.value} value={cat.value}>
                    {cat.label}
                  </option>
                ))}
              </select>
            </div>

            <div className="grid gap-2">
              <label className="text-sm font-medium">Base URL</label>
              <Input
                value={formData.base_url}
                onChange={(e) =>
                  setFormData({ ...formData, base_url: e.target.value })
                }
                placeholder={
                  isWebSearchForm
                    ? webSearchVendorOption(formData.vendor)?.defaultBaseUrl ??
                      "https://api.exa.ai"
                    : "https://api.example.com/v1"
                }
              />
              <p className="text-xs text-muted-foreground">
                {isWebSearchForm
                  ? "Prefilled with the type's public API; change it only for a proxy or regional endpoint."
                  : "Optional when endpoints are provided."}
              </p>
            </div>

            {!isWebSearchForm && (
            <div className="grid gap-2">
              <label className="text-sm font-medium">
                Endpoints (one per line or JSON array)
              </label>
              <textarea
                value={formData.endpoints}
                onChange={(e) =>
                  setFormData({ ...formData, endpoints: e.target.value })
                }
                placeholder={`${formData.base_url || "https://api.example.com/v1"}\nhttps://backup.example.com/v1`}
                rows={3}
                className="flex w-full rounded-md border border-input bg-background px-3 py-2 text-sm font-mono"
              />
              <p className="text-xs text-muted-foreground">
                Enter one endpoint per line, or use comma-separated values. Leave blank to use Base URL fallback.
              </p>
            </div>
            )}

            {formData.category === "embedding" && (
              <>
                <div className="grid gap-2">
                  <label className="text-sm font-medium">
                    Embedding Model
                  </label>
                  <Input
                    value={formData.embedding_model}
                    onChange={(e) =>
                      setFormData({
                        ...formData,
                        embedding_model: e.target.value,
                      })
                    }
                    placeholder="Qwen/Qwen3-Embedding-4B"
                  />
                  <p className="text-xs text-muted-foreground">
                    Model ID sent in the <code>model</code> field of{" "}
                    <code>/v1/embeddings</code> requests (e.g.{" "}
                    <code>Qwen/Qwen3-Embedding-4B</code>,{" "}
                    <code>BAAI/bge-m3</code>,{" "}
                    <code>text-embedding-3-small</code>).
                  </p>
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">
                    Embedding Dimension
                  </label>
                  <Input
                    type="number"
                    inputMode="numeric"
                    min={1}
                    value={formData.embedding_dimension}
                    onChange={(e) =>
                      setFormData({
                        ...formData,
                        embedding_dimension: e.target.value,
                      })
                    }
                    placeholder="1536"
                  />
                  <p className="text-xs text-muted-foreground">
                    Must match the pgvector column (currently{" "}
                    <code>vector(1536)</code>). Use Matryoshka truncation when
                    the model supports it.
                  </p>
                </div>
              </>
            )}

            {isWebSearchForm && (
              <div className="grid gap-4 rounded-lg border p-3">
                <div>
                  <p className="text-sm font-medium">Web search settings</p>
                  <p className="text-xs text-muted-foreground">
                    Prices are USD per 1,000 calls (at most 3 decimal places; 0
                    means free). Web search providers have no models to sync.
                  </p>
                </div>

                <div className="grid gap-2 sm:grid-cols-2">
                  <div className="flex items-center gap-2">
                    <Checkbox
                      id="web_search_supports_search"
                      checked={formData.web_search.supportsSearch}
                      onCheckedChange={(checked: boolean | "indeterminate") =>
                        updateWebSearch({ supportsSearch: checked === true })
                      }
                    />
                    <label htmlFor="web_search_supports_search" className="text-sm">
                      Supports search
                    </label>
                  </div>
                  <div className="flex items-center gap-2">
                    <Checkbox
                      id="web_search_supports_fetch"
                      checked={formData.web_search.supportsFetch}
                      onCheckedChange={(checked: boolean | "indeterminate") =>
                        updateWebSearch({ supportsFetch: checked === true })
                      }
                    />
                    <label htmlFor="web_search_supports_fetch" className="text-sm">
                      Supports fetch
                    </label>
                  </div>
                </div>
                <FieldError message={webSearchErrors.supportsSearch} />
                {formData.vendor === "serper" && formData.web_search.supportsFetch && (
                  <p className="text-xs text-muted-foreground">
                    Serper&apos;s page-fetch API has not been verified with Tokamak.
                  </p>
                )}

                {formData.vendor === "exa" && (
                  <div className="grid gap-2">
                    <label htmlFor="web_search_mode" className="text-sm font-medium">
                      Search mode
                    </label>
                    <select
                      id="web_search_mode"
                      value={formData.web_search.mode}
                      onChange={(e) => updateWebSearch({ mode: e.target.value as ExaMode })}
                      className="flex h-10 w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
                    >
                      {EXA_MODES.map((mode) => (
                        <option key={mode} value={mode}>
                          {mode}
                        </option>
                      ))}
                    </select>
                    <FieldError message={webSearchErrors.mode} />
                  </div>
                )}

                <div className="grid gap-4 sm:grid-cols-2">
                  {formData.web_search.supportsSearch && (
                    <div className="grid gap-2 content-start">
                      <label htmlFor="web_search_price_search" className="text-sm font-medium">
                        Price per 1K searches (USD)
                      </label>
                      <Input
                        id="web_search_price_search"
                        inputMode="decimal"
                        value={formData.web_search.pricePer1kSearches}
                        onChange={(e) => updateWebSearch({ pricePer1kSearches: e.target.value })}
                        placeholder="5"
                      />
                      <FieldError message={webSearchErrors.pricePer1kSearches} />
                    </div>
                  )}
                  {formData.web_search.supportsFetch && (
                    <div className="grid gap-2 content-start">
                      <label htmlFor="web_search_price_fetch" className="text-sm font-medium">
                        Price per 1K fetches (USD)
                      </label>
                      <Input
                        id="web_search_price_fetch"
                        inputMode="decimal"
                        value={formData.web_search.pricePer1kFetches}
                        onChange={(e) => updateWebSearch({ pricePer1kFetches: e.target.value })}
                        placeholder="1"
                      />
                      <FieldError message={webSearchErrors.pricePer1kFetches} />
                    </div>
                  )}
                </div>

                <div className="grid gap-4 sm:grid-cols-2">
                  <div className="grid gap-2 content-start">
                    <label htmlFor="web_search_max_results" className="text-sm font-medium">
                      Max results per search
                    </label>
                    <Input
                      id="web_search_max_results"
                      type="number"
                      inputMode="numeric"
                      min={MAX_RESULTS_RANGE.min}
                      max={MAX_RESULTS_RANGE.max}
                      value={formData.web_search.maxResults}
                      onChange={(e) => updateWebSearch({ maxResults: e.target.value })}
                    />
                    <FieldError message={webSearchErrors.maxResults} />
                  </div>
                  <div className="grid gap-2 content-start">
                    <label htmlFor="web_search_max_fetch_chars" className="text-sm font-medium">
                      Max fetch characters
                    </label>
                    <Input
                      id="web_search_max_fetch_chars"
                      type="number"
                      inputMode="numeric"
                      min={MAX_FETCH_CHARACTERS_RANGE.min}
                      max={MAX_FETCH_CHARACTERS_RANGE.max}
                      value={formData.web_search.maxFetchCharacters}
                      onChange={(e) => updateWebSearch({ maxFetchCharacters: e.target.value })}
                    />
                    <FieldError message={webSearchErrors.maxFetchCharacters} />
                  </div>
                </div>

                <div className="grid gap-2">
                  <div className="flex items-center gap-2">
                    <Checkbox
                      id="web_search_default_search"
                      checked={formData.web_search.supportsSearch && formData.web_search.defaultSearch}
                      disabled={!formData.web_search.supportsSearch}
                      onCheckedChange={(checked: boolean | "indeterminate") =>
                        updateWebSearch({ defaultSearch: checked === true })
                      }
                    />
                    <label htmlFor="web_search_default_search" className="text-sm">
                      Default search provider
                    </label>
                  </div>
                  <div className="flex items-center gap-2">
                    <Checkbox
                      id="web_search_default_fetch"
                      checked={formData.web_search.supportsFetch && formData.web_search.defaultFetch}
                      disabled={!formData.web_search.supportsFetch}
                      onCheckedChange={(checked: boolean | "indeterminate") =>
                        updateWebSearch({ defaultFetch: checked === true })
                      }
                    />
                    <label htmlFor="web_search_default_fetch" className="text-sm">
                      Default fetch provider
                    </label>
                  </div>
                  <p className="text-xs text-muted-foreground">
                    The default answers <code>/v1/web_search</code> or{" "}
                    <code>/v1/web_fetch</code> calls that name no provider. Saving
                    a default clears the flag on every other provider.
                  </p>
                </div>
              </div>
            )}

            <div className="grid gap-2">
              <label className="text-sm font-medium">API Key</label>
              <Input
                type="password"
                value={formData.api_key}
                onChange={(e) =>
                  setFormData({ ...formData, api_key: e.target.value })
                }
                placeholder={editDialogOpen ? "Leave empty to keep current" : "sk-..."}
              />
            </div>

            <div className="grid gap-2">
              <label className="text-sm font-medium">Description</label>
              <textarea
                value={formData.description}
                onChange={(e) =>
                  setFormData({ ...formData, description: e.target.value })
                }
                placeholder="Optional description for this provider"
                className="flex min-h-[60px] w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
              />
            </div>

            <div className="space-y-3">
              <div className="flex items-center justify-between">
                <div className="flex items-center gap-2">
                  <Checkbox
                    id="active"
                    checked={formData.active}
                    onCheckedChange={(checked: boolean | "indeterminate") =>
                      setFormData({ ...formData, active: checked === true })
                    }
                  />
                  <label htmlFor="active" className="text-sm">
                    Active
                  </label>
                </div>
                <span className="text-xs text-muted-foreground">
                  Enable this provider
                </span>
              </div>
            </div>

            {createDialogOpen && formData.category === "llm" && (
              <div className="pt-2">{renderModelPreviewPicker("create")}</div>
            )}

            {/* Provider ID (read-only, only shown when editing) */}
            {editDialogOpen && providerToEdit && (
              <div className="pt-4 border-t">
                <p className="text-sm text-muted-foreground">
                  <span className="font-medium">Provider ID:</span>{" "}
                  <span className="font-mono">{providerToEdit.id}</span>
                </p>
              </div>
            )}
          </div>
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="outline">Cancel</Button>
            </DialogClose>
            <Button
              onClick={editDialogOpen ? handleUpdate : handleCreate}
              disabled={!canSubmitProvider}
            >
              {isSubmitting ? (
                <Loader2 className="w-4 h-4 animate-spin mr-2" />
              ) : null}
              {editDialogOpen ? "Save Changes" : "Add Provider"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Sync Dialog */}
      <Dialog
        open={syncDialogOpen}
        onOpenChange={(open: boolean) => {
          setSyncDialogOpen(open);
          if (!open) {
            setProviderToSync(null);
            resetPreviewState();
          }
        }}
      >
        <DialogContent className="sm:max-w-[700px] max-h-[90vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>Sync Provider Models</DialogTitle>
            <DialogDescription>
              Fetch and synchronize models from{" "}
              <span className="font-semibold">{providerToSync?.name}</span>.
            </DialogDescription>
          </DialogHeader>
          <div className="py-4">{renderModelPreviewPicker("sync")}</div>
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="outline">Cancel</Button>
            </DialogClose>
            <Button
              onClick={handleSync}
              disabled={
                syncingProvider === providerToSync?.id ||
                isPreviewLoading ||
                !previewHasScanned
              }
            >
              {syncingProvider === providerToSync?.id ? (
                <Loader2 className="w-4 h-4 animate-spin mr-2" />
              ) : (
                <RefreshCw className="w-4 h-4 mr-2" />
              )}
              Sync Models
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Delete Confirmation Dialog */}
      <Dialog open={deleteDialogOpen} onOpenChange={setDeleteDialogOpen}>
        <DialogContent className="sm:max-w-[500px]">
          <DialogHeader>
            <DialogTitle>Delete Provider</DialogTitle>
            <DialogDescription>
              This will permanently delete{" "}
              <span className="font-semibold">{providerToDelete?.name}</span> and
              all {providerToDelete?.model_count || 0} associated models. This action
              cannot be undone.
            </DialogDescription>
          </DialogHeader>
          <div className="py-4">
            <label className="text-sm font-medium">
              Type "Approved" to confirm deletion
            </label>
            <Input
              value={deleteConfirmText}
              onChange={(e) => setDeleteConfirmText(e.target.value)}
              placeholder="Approved"
              className="mt-2"
            />
          </div>
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="outline">Cancel</Button>
            </DialogClose>
            <Button
              variant="destructive"
              onClick={handleDelete}
              disabled={deleteConfirmText !== "Approved" || isSubmitting}
            >
              {isSubmitting ? (
                <Loader2 className="w-4 h-4 animate-spin mr-2" />
              ) : null}
              Delete
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}

