import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import {
  ChevronDown,
  ArrowLeft,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  BookOpen,
  X,
  Loader2,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  Search,
} from "lucide-react";
import { Alert, AlertDescription, AlertTitle, Button, Checkbox, PageHeader, toast } from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import { ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import {
  Dialog,
  DialogClose,
  DialogContent,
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
import { modelCatalogService } from "@/services/admin-service";

// Edit tab type removed - now using single scrollable form

// Instruct types from platform
const INSTRUCT_TYPES = [
  "none",
  "airoboros",
  "alpaca",
  "alpaca-modif",
  "chatml",
  "claude",
  "code-llama",
  "gemma",
  "llama2",
  "llama3",
  "mistral",
  "nemotron",
  "neural",
  "openchat",
  "phi3",
  "rwkv",
  "vicuna",
  "zephyr",
  "deepseek-r1",
  "deepseek-v3.1",
  "qwq",
  "qwen3",
];

// Tokenizers from platform
const TOKENIZERS = [
  "Router",
  "Media",
  "Other",
  "GPT",
  "Claude",
  "Gemini",
  "Grok",
  "Cohere",
  "Nova",
  "Qwen",
  "Yi",
  "DeepSeek",
  "Mistral",
  "Llama2",
  "Llama3",
  "Llama4",
  "PaLM",
  "RWKV",
  "Qwen3",
];

// Supported parameter names
const PARAMETER_NAMES = [
  "temperature",
  "top_p",
  "top_k",
  "presence_penalty",
  "repetition_penalty",
  "frequency_penalty",
  "max_tokens",
  "logit_bias",
  "logprobs",
  "top_logprobs",
  "seed",
  "response_format",
  "structured_outputs",
  "stop",
  "tools",
  "tool_choice",
  "parallel_tool_calls",
  "include_reasoning",
  "reasoning",
  "web_search_options",
  "verbosity",
];

interface CatalogFormData {
  model_display_name: string;
  description: string;
  family: string;
  status: string;
  is_moderated: boolean;
  experimental: boolean;
  requires_feature_flag: string;
  context_length: number | undefined;
  tags: string;
  notes: string;
  supports_images: boolean;
  supports_audio: boolean;
  supports_video: boolean;
  supports_reasoning: boolean;
  supports_embeddings: boolean;
  supports_tools: boolean;
  supports_browser: boolean;
  supports_instruct: boolean;
  // Architecture fields
  instruct_type: string;
  tokenizer: string;
  modality: string;
  input_modalities: string[];
  output_modalities: string[];
  // Supported parameters
  param_names: string[];
  default_temperature: string;
  default_top_p: string;
  default_top_k: string;
  default_presence_penalty: string;
  default_repetition_penalty: string;
  default_frequency_penalty: string;
}

const defaultFormData: CatalogFormData = {
  model_display_name: "",
  description: "",
  family: "",
  status: "",
  is_moderated: false,
  experimental: false,
  requires_feature_flag: "",
  context_length: undefined,
  tags: "",
  notes: "",
  supports_images: false,
  supports_audio: false,
  supports_video: false,
  supports_reasoning: false,
  supports_embeddings: false,
  supports_tools: false,
  supports_browser: false,
  supports_instruct: false,
  // Architecture fields
  instruct_type: "",
  tokenizer: "",
  modality: "",
  input_modalities: [],
  output_modalities: [],
  // Supported parameters
  param_names: [],
  default_temperature: "",
  default_top_p: "",
  default_top_k: "",
  default_presence_penalty: "",
  default_repetition_penalty: "",
  default_frequency_penalty: "",
};

export function CatalogsManagement() {
  const [catalogs, setCatalogs] = useState<ModelCatalog[]>([]);
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [searchQuery, setSearchQuery] = useState("");
  const [familyFilter, setFamilyFilter] = useState("");
  const [statusFilter, setStatusFilter] = useState<"all" | "active" | "inactive">("all");
  const [expandedCatalog, setExpandedCatalog] = useState<string | null>(null);

  // Capability filters
  const [capabilityFilters, setCapabilityFilters] = useState({
    supports_images: false,
    supports_audio: false,
    supports_video: false,
    supports_reasoning: false,
    supports_embeddings: false,
    supports_tools: false,
    supports_browser: false,
  });

  const [pagination, setPagination] = useState({
    page: 1,
    limit: 20,
    total: 0,
  });

  // Dialog states
  const [editDialogOpen, setEditDialogOpen] = useState(false);
  const [catalogToEdit, setCatalogToEdit] = useState<ModelCatalog | null>(null);
  // Removed tab state - now using single scrollable form

  // Form state
  const [formData, setFormData] = useState<CatalogFormData>(defaultFormData);
  const [isSubmitting, setIsSubmitting] = useState(false);

  useEffect(() => {
    loadCatalogs();
  }, [pagination.page, familyFilter, statusFilter, capabilityFilters]);

  async function loadCatalogs() {
    try {
      setIsLoading(true);
      setError(null);
      const params: Record<string, unknown> = {
        // The API takes limit/offset (query.Pagination), not a page number — a
        // `page` param is silently ignored, so every "Next page" refetched the
        // first page while the label advanced.
        offset: (pagination.page - 1) * pagination.limit,
        limit: pagination.limit,
      };
      if (familyFilter) {
        params.family = familyFilter;
      }
      if (statusFilter !== "all") {
        params.active = statusFilter === "active";
      }
      // Apply capability filters
      Object.entries(capabilityFilters).forEach(([key, value]) => {
        if (value) {
          params[key] = true;
        }
      });

      const response = await modelCatalogService.listModelCatalogs(params);
      setCatalogs(response.data || []);
      setPagination((prev) => ({ ...prev, total: response.total || 0 }));
    } catch (err) {
      console.error("Failed to load catalogs:", err);
      setError("Failed to load model catalogs");
    } finally {
      setIsLoading(false);
    }
  }

  async function handleUpdate() {
    if (!catalogToEdit) return;

    try {
      setIsSubmitting(true);

      // Build default parameters object
      const defaultParams: Record<string, number> = {};
      if (formData.default_temperature) {
        const val = parseFloat(formData.default_temperature);
        if (!isNaN(val)) defaultParams.temperature = val;
      }
      if (formData.default_top_p) {
        const val = parseFloat(formData.default_top_p);
        if (!isNaN(val)) defaultParams.top_p = val;
      }
      if (formData.default_top_k) {
        const val = parseInt(formData.default_top_k);
        if (!isNaN(val)) defaultParams.top_k = val;
      }
      if (formData.default_presence_penalty) {
        const val = parseFloat(formData.default_presence_penalty);
        if (!isNaN(val)) defaultParams.presence_penalty = val;
      }
      if (formData.default_repetition_penalty) {
        const val = parseFloat(formData.default_repetition_penalty);
        if (!isNaN(val)) defaultParams.repetition_penalty = val;
      }
      if (formData.default_frequency_penalty) {
        const val = parseFloat(formData.default_frequency_penalty);
        if (!isNaN(val)) defaultParams.frequency_penalty = val;
      }

      const updateData: Record<string, unknown> = {
        model_display_name: formData.model_display_name,
        description: formData.description,
        family: formData.family,
        status: formData.status,
        is_moderated: formData.is_moderated,
        experimental: formData.experimental,
        requires_feature_flag: formData.requires_feature_flag || null,
        context_length: formData.context_length,
        tags: formData.tags ? formData.tags.split(",").map((t) => t.trim()).filter(Boolean) : [],
        notes: formData.notes,
        supports_images: formData.supports_images,
        supports_audio: formData.supports_audio,
        supports_video: formData.supports_video,
        supports_reasoning: formData.supports_reasoning,
        supports_embeddings: formData.supports_embeddings,
        supports_tools: formData.supports_tools,
        supports_browser: formData.supports_browser,
        supports_instruct: formData.supports_instruct,
        // Architecture
        architecture: {
          instruct_type: formData.instruct_type || undefined,
          tokenizer: formData.tokenizer || undefined,
          modality: formData.modality || undefined,
          input_modalities: formData.input_modalities.length > 0 ? formData.input_modalities : undefined,
          output_modalities: formData.output_modalities.length > 0 ? formData.output_modalities : undefined,
        },
        // Supported parameters
        supported_parameters: {
          names: formData.param_names,
          default: Object.keys(defaultParams).length > 0 ? defaultParams : undefined,
        },
      };

      await modelCatalogService.updateModelCatalog(catalogToEdit.public_id, updateData);
      setEditDialogOpen(false);
      setCatalogToEdit(null);
      resetForm();
      toast.success("Catalog updated");
      await loadCatalogs();
    } catch (err) {
      console.error("Failed to update catalog:", err);
      toast.error("Failed to update catalog");
    } finally {
      setIsSubmitting(false);
    }
  }

  function resetForm() {
    setFormData(defaultFormData);
  }

  function openEditDialog(catalog: ModelCatalog) {
    setCatalogToEdit(catalog);

    // Parse architecture
    const arch = typeof catalog.architecture === "object" ? catalog.architecture : {};
    const archAny = arch as Record<string, unknown>;

    // Parse supported parameters
    const supportedParams = catalog.supported_parameters as Record<string, unknown> | undefined;
    const paramNames = Array.isArray((supportedParams as any)?.names)
      ? (supportedParams as any).names
      : [];
    const defaultParamValues = (supportedParams as any)?.default || {};

    setFormData({
      model_display_name: catalog.model_display_name || "",
      description: catalog.description || "",
      family: catalog.family || "",
      status: catalog.status || "",
      is_moderated: catalog.is_moderated || false,
      experimental: catalog.experimental || false,
      requires_feature_flag: catalog.requires_feature_flag || "",
      context_length: catalog.context_length,
      tags: catalog.tags?.join(", ") || "",
      notes: catalog.notes || "",
      supports_images: catalog.supports_images || false,
      supports_audio: catalog.supports_audio || false,
      supports_video: catalog.supports_video || false,
      supports_reasoning: catalog.supports_reasoning || false,
      supports_embeddings: catalog.supports_embeddings || false,
      supports_tools: catalog.supports_tools || false,
      supports_browser: catalog.supports_browser || false,
      supports_instruct: catalog.supports_instruct || false,
      // Architecture
      instruct_type: (archAny.instruct_type as string) || "",
      tokenizer: (archAny.tokenizer as string) || "",
      modality: (archAny.modality as string) || "",
      input_modalities: Array.isArray(archAny.input_modalities) ? archAny.input_modalities : [],
      output_modalities: Array.isArray(archAny.output_modalities) ? archAny.output_modalities : [],
      // Supported parameters
      param_names: paramNames,
      default_temperature: defaultParamValues.temperature?.toString() || "",
      default_top_p: defaultParamValues.top_p?.toString() || "",
      default_top_k: defaultParamValues.top_k?.toString() || "",
      default_presence_penalty: defaultParamValues.presence_penalty?.toString() || "",
      default_repetition_penalty: defaultParamValues.repetition_penalty?.toString() || "",
      default_frequency_penalty: defaultParamValues.frequency_penalty?.toString() || "",
    });
    setEditDialogOpen(true);
  }

  function toggleInputModality(modality: string) {
    const current = formData.input_modalities;
    if (current.includes(modality)) {
      setFormData({ ...formData, input_modalities: current.filter((m) => m !== modality) });
    } else {
      setFormData({ ...formData, input_modalities: [...current, modality] });
    }
  }

  function toggleOutputModality(modality: string) {
    const current = formData.output_modalities;
    if (current.includes(modality)) {
      setFormData({ ...formData, output_modalities: current.filter((m) => m !== modality) });
    } else {
      setFormData({ ...formData, output_modalities: [...current, modality] });
    }
  }

  function toggleParamName(param: string) {
    const current = formData.param_names;
    if (current.includes(param)) {
      setFormData({ ...formData, param_names: current.filter((p) => p !== param) });
    } else {
      setFormData({ ...formData, param_names: [...current, param] });
    }
  }

  // Get unique families for filter
  const families = [...new Set(catalogs.map((c) => c.family).filter(Boolean))].sort();

  const filteredCatalogs = catalogs.filter(
    (c) =>
      c.model_display_name?.toLowerCase().includes(searchQuery.toLowerCase()) ||
      c.public_id?.toLowerCase().includes(searchQuery.toLowerCase())
  );

  const totalPages = Math.ceil(pagination.total / pagination.limit);
  const hasCapabilityFilters = Object.values(capabilityFilters).some(Boolean);

  if (isLoading && catalogs.length === 0) {
    return (
      <div className="flex items-center justify-center min-h-[400px]">
        <div className="text-center">
          <Loader2 className="w-8 h-8 animate-spin mx-auto mb-4 text-primary" />
          <p className="text-sm text-muted-foreground">Loading catalogs...</p>
        </div>
      </div>
    );
  }

  if (error) {
    return (
      <div className="rounded-lg border border-destructive/50 bg-destructive/10 p-6">
        <h3 className="text-lg font-semibold text-destructive mb-2">Error</h3>
        <p className="text-sm text-muted-foreground">{error}</p>
        <Button onClick={loadCatalogs} variant="outline" className="mt-4">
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
        title="Model Catalogs"
        description="Model metadata: architecture, parameters, tags and notes"
      />

      <Alert>
        <AlertTitle>Lifecycle and prices are set in the Models area</AlertTitle>
        <AlertDescription>
          <p>
            Whether a model is served is shown read-only in the Active column. In the default sync mode a
            provider's sync still adds served models; a model created in the console is served once it goes live.
            Prices are versioned per offering. Open{" "}
            <Link to="/models" className="underline underline-offset-2">
              Models
            </Link>{" "}
            to take a model live, retire it, or change what it sells at.
          </p>
        </AlertDescription>
      </Alert>

      {/* Filters */}
      <div className="space-y-4">
        <div className="flex flex-wrap items-center gap-4">
          <div className="relative flex-1 min-w-[200px] max-w-sm">
            <Search className="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-muted-foreground" />
            <Input
              placeholder="Search catalogs..."
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              className="pl-9"
            />
          </div>

          <select
            value={familyFilter}
            onChange={(e) => {
              setFamilyFilter(e.target.value);
              setPagination((prev) => ({ ...prev, page: 1 }));
            }}
            className="flex h-10 rounded-md border border-input bg-background px-3 py-2 text-sm"
          >
            <option value="">All Families</option>
            {families.map((family) => (
              <option key={family} value={family}>
                {family}
              </option>
            ))}
          </select>

          <div className="flex items-center gap-2 border rounded-md p-1">
            <Button
              variant={statusFilter === "all" ? "secondary" : "ghost"}
              size="sm"
              onClick={() => {
                setStatusFilter("all");
                setPagination((prev) => ({ ...prev, page: 1 }));
              }}
            >
              All
            </Button>
            <Button
              variant={statusFilter === "active" ? "secondary" : "ghost"}
              size="sm"
              onClick={() => {
                setStatusFilter("active");
                setPagination((prev) => ({ ...prev, page: 1 }));
              }}
            >
              Active
            </Button>
            <Button
              variant={statusFilter === "inactive" ? "secondary" : "ghost"}
              size="sm"
              onClick={() => {
                setStatusFilter("inactive");
                setPagination((prev) => ({ ...prev, page: 1 }));
              }}
            >
              Inactive
            </Button>
          </div>

          <Button variant="outline" onClick={loadCatalogs}>
            <RefreshCw className="w-4 h-4 mr-2" />
            Refresh
          </Button>
        </div>

        {/* Capability Filters */}
        <div className="flex flex-wrap items-center gap-3 p-3 bg-muted/50 rounded-lg">
          <span className="text-sm font-medium text-muted-foreground">Capabilities:</span>
          <ToggleGroup
            type="multiple"
            value={(
              [
                "supports_images",
                "supports_audio",
                "supports_video",
                "supports_reasoning",
                "supports_embeddings",
                "supports_tools",
                "supports_browser",
              ] as const
            ).filter((k) => capabilityFilters[k])}
            onValueChange={(next) => {
              const nextSet = new Set(next);
              setCapabilityFilters({
                supports_images: nextSet.has("supports_images"),
                supports_audio: nextSet.has("supports_audio"),
                supports_video: nextSet.has("supports_video"),
                supports_reasoning: nextSet.has("supports_reasoning"),
                supports_embeddings: nextSet.has("supports_embeddings"),
                supports_tools: nextSet.has("supports_tools"),
                supports_browser: nextSet.has("supports_browser"),
              });
              setPagination((prev) => ({ ...prev, page: 1 }));
            }}
            variant="segmented"
            size="sm"
            aria-label="Capability filters"
          >
            {[
              { key: "supports_images", label: "Vision" },
              { key: "supports_audio", label: "Audio" },
              { key: "supports_video", label: "Video" },
              { key: "supports_reasoning", label: "Reasoning" },
              { key: "supports_embeddings", label: "Embeddings" },
              { key: "supports_tools", label: "Tools" },
              { key: "supports_browser", label: "Browser" },
            ].map(({ key, label }) => (
              <ToggleGroupItem key={key} value={key}>
                {label}
              </ToggleGroupItem>
            ))}
          </ToggleGroup>
          {hasCapabilityFilters && (
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                setCapabilityFilters({
                  supports_images: false,
                  supports_audio: false,
                  supports_video: false,
                  supports_reasoning: false,
                  supports_embeddings: false,
                  supports_tools: false,
                  supports_browser: false,
                });
                setPagination((prev) => ({ ...prev, page: 1 }));
              }}
            >
              Clear
            </Button>
          )}
        </div>
      </div>

      <div className="text-sm text-muted-foreground">
        Showing {filteredCatalogs.length} of {pagination.total} catalogs
      </div>

      {/* Catalogs RiListUnordered */}
      <div className="space-y-3">
        {filteredCatalogs.length === 0 ? (
          <div className="text-center py-12 text-muted-foreground border rounded-lg">
            {searchQuery || familyFilter || statusFilter !== "all" || hasCapabilityFilters
              ? "No catalogs match your filters"
              : "No catalogs found"}
          </div>
        ) : (
          filteredCatalogs.map((catalog) => (
            <div
              key={catalog.id}
              className="bg-card rounded-lg border overflow-hidden"
            >
              <div className="p-4 flex items-start justify-between">
                <div
                  className="flex items-start gap-3 flex-1 cursor-pointer"
                  onClick={() =>
                    setExpandedCatalog(expandedCatalog === catalog.id ? null : catalog.id)
                  }
                >
                  <div className="bg-indigo-100 dark:bg-indigo-900/20 p-2 rounded mt-1">
                    <BookOpen className="w-5 h-5 text-indigo-600" />
                  </div>
                  <div className="flex-1">
                    <div className="flex items-center gap-2 flex-wrap">
                      <h3 className="font-semibold">
                        {catalog.model_display_name || catalog.public_id}
                      </h3>
                      <span
                        className={`px-2 py-0.5 text-xs rounded-full ${
                          catalog.active
                            ? "bg-green-100 text-green-700 dark:bg-green-900/20 dark:text-green-400"
                            : "bg-gray-100 text-gray-600 dark:bg-gray-800 dark:text-gray-400"
                        }`}
                      >
                        {catalog.active ? "Active" : "Inactive"}
                      </span>
                      {catalog.experimental && (
                        <span className="px-2 py-0.5 text-xs rounded-full bg-yellow-100 text-yellow-700 dark:bg-yellow-900/20 dark:text-yellow-400">
                          Experimental
                        </span>
                      )}
                      {catalog.requires_feature_flag && (
                        <span className="px-2 py-0.5 text-xs rounded-full bg-purple-100 text-purple-700 dark:bg-purple-900/20 dark:text-purple-400">
                          {catalog.requires_feature_flag}
                        </span>
                      )}
                    </div>
                    <div className="text-sm text-muted-foreground mt-1">
                      {catalog.family && `Family: ${catalog.family} | `}
                      ID: {catalog.public_id}
                    </div>
                    {catalog.description && (
                      <p className="text-sm text-muted-foreground mt-1 line-clamp-2">
                        {catalog.description}
                      </p>
                    )}
                    <div className="flex flex-wrap gap-1 mt-2">
                      {catalog.supports_images && (
                        <span className="px-2 py-0.5 text-xs bg-blue-100 text-blue-700 dark:bg-blue-900/20 dark:text-blue-400 rounded">
                          Vision
                        </span>
                      )}
                      {catalog.supports_audio && (
                        <span className="px-2 py-0.5 text-xs bg-blue-100 text-blue-700 dark:bg-blue-900/20 dark:text-blue-400 rounded">
                          Audio
                        </span>
                      )}
                      {catalog.supports_video && (
                        <span className="px-2 py-0.5 text-xs bg-blue-100 text-blue-700 dark:bg-blue-900/20 dark:text-blue-400 rounded">
                          Video
                        </span>
                      )}
                      {catalog.supports_reasoning && (
                        <span className="px-2 py-0.5 text-xs bg-blue-100 text-blue-700 dark:bg-blue-900/20 dark:text-blue-400 rounded">
                          Reasoning
                        </span>
                      )}
                      {catalog.supports_tools && (
                        <span className="px-2 py-0.5 text-xs bg-blue-100 text-blue-700 dark:bg-blue-900/20 dark:text-blue-400 rounded">
                          Tools
                        </span>
                      )}
                    </div>
                  </div>
                  <div className="flex items-center">
                    {expandedCatalog === catalog.id ? (
                      <ChevronUp className="w-5 h-5 text-muted-foreground" />
                    ) : (
                      <ChevronDown className="w-5 h-5 text-muted-foreground" />
                    )}
                  </div>
                </div>
                <div className="ml-4">
                  <DropDrawer>
                    <DropDrawerTrigger asChild>
                      <Button variant="ghost" size="sm">
                        <MoreHorizontal className="w-4 h-4" />
                      </Button>
                    </DropDrawerTrigger>
                    <DropDrawerContent className="w-56">
                      <DropDrawerItem onClick={() => openEditDialog(catalog)}>
                        <div className="flex gap-2 items-center">
                          <Pencil className="w-4 h-4" />
                          <span>Edit Catalog</span>
                        </div>
                      </DropDrawerItem>
                    </DropDrawerContent>
                  </DropDrawer>
                </div>
              </div>

              {expandedCatalog === catalog.id && (
                <div className="border-t p-4 bg-muted/20">
                  <div className="grid grid-cols-1 md:grid-cols-2 gap-6">
                    <div className="space-y-3">
                      <h4 className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                        Details
                      </h4>
                      <div className="space-y-2 text-sm">
                        {catalog.status && (
                          <div>
                            <span className="text-muted-foreground">Status: </span>
                            {catalog.status}
                          </div>
                        )}
                        {catalog.context_length && (
                          <div>
                            <span className="text-muted-foreground">Context: </span>
                            {(catalog.context_length / 1000).toFixed(0)}K tokens
                          </div>
                        )}
                        {catalog.is_moderated !== undefined && (
                          <div>
                            <span className="text-muted-foreground">Moderated: </span>
                            {catalog.is_moderated ? "Yes" : "No"}
                          </div>
                        )}
                        {catalog.tags && catalog.tags.length > 0 && (
                          <div>
                            <span className="text-muted-foreground">Tags: </span>
                            {catalog.tags.join(", ")}
                          </div>
                        )}
                      </div>
                    </div>
                    <div className="space-y-3">
                      <h4 className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                        Architecture
                      </h4>
                      {catalog.architecture && typeof catalog.architecture === "object" ? (
                        <div className="space-y-2 text-sm">
                          {(catalog.architecture as any).instruct_type && (
                            <div>
                              <span className="text-muted-foreground">Instruct: </span>
                              {(catalog.architecture as any).instruct_type}
                            </div>
                          )}
                          {(catalog.architecture as any).tokenizer && (
                            <div>
                              <span className="text-muted-foreground">Tokenizer: </span>
                              {(catalog.architecture as any).tokenizer}
                            </div>
                          )}
                          {(catalog.architecture as any).input_modalities?.length > 0 && (
                            <div>
                              <span className="text-muted-foreground">Input: </span>
                              {(catalog.architecture as any).input_modalities.join(", ")}
                            </div>
                          )}
                          {(catalog.architecture as any).output_modalities?.length > 0 && (
                            <div>
                              <span className="text-muted-foreground">Output: </span>
                              {(catalog.architecture as any).output_modalities.join(", ")}
                            </div>
                          )}
                        </div>
                      ) : (
                        <p className="text-sm text-muted-foreground">No architecture info</p>
                      )}
                    </div>
                  </div>
                  {catalog.notes && (
                    <div className="mt-4 pt-4 border-t">
                      <h4 className="text-xs font-semibold text-muted-foreground uppercase tracking-wider mb-2">
                        Notes
                      </h4>
                      <p className="text-sm text-muted-foreground">{catalog.notes}</p>
                    </div>
                  )}
                </div>
              )}
            </div>
          ))
        )}
      </div>

      {/* Pagination */}
      {totalPages > 1 && (
        <div className="flex items-center justify-between">
          <div className="text-sm text-muted-foreground">
            Page {pagination.page} of {totalPages}
          </div>
          <div className="flex gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={() => setPagination((prev) => ({ ...prev, page: prev.page - 1 }))}
              disabled={pagination.page <= 1}
            >
              <ChevronLeft className="w-4 h-4 mr-1" />
              Previous
            </Button>
            <Button
              variant="outline"
              size="sm"
              onClick={() => setPagination((prev) => ({ ...prev, page: prev.page + 1 }))}
              disabled={pagination.page >= totalPages}
            >
              Next
              <ChevronRight className="w-4 h-4 ml-1" />
            </Button>
          </div>
        </div>
      )}

      {/* Edit Catalog Dialog - Single scrollable form like platform */}
      <Dialog
        open={editDialogOpen}
        onOpenChange={(open) => {
          if (!open) {
            setEditDialogOpen(false);
            setCatalogToEdit(null);
            resetForm();
          }
        }}
      >
        <DialogContent className="sm:max-w-[700px] max-h-[90vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>Edit Catalog</DialogTitle>
          </DialogHeader>

          <div className="space-y-6 py-4">
            {/* Catalog ID (Read-only) */}
            <div className="bg-muted/30 p-3 rounded-md">
              <label className="block text-sm font-medium mb-1">Catalog ID (Read-only)</label>
              <code className="block text-sm text-muted-foreground">{catalogToEdit?.public_id}</code>
            </div>

            {/* Basic Information */}
            <div className="border-t pt-4">
              <h3 className="text-lg font-semibold mb-3">Basic Information</h3>
              <div className="space-y-4">
                <div className="grid gap-2">
                  <label className="text-sm font-medium">
                    Model Display Name <span className="text-red-500">*</span>
                  </label>
                  <Input
                    value={formData.model_display_name}
                    onChange={(e) =>
                      setFormData({ ...formData, model_display_name: e.target.value })
                    }
                    placeholder="e.g., GPT-4 Turbo"
                  />
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">Description</label>
                  <textarea
                    value={formData.description}
                    onChange={(e) =>
                      setFormData({ ...formData, description: e.target.value })
                    }
                    placeholder="Brief description of the model..."
                    rows={2}
                    className="flex w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
                  />
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">Family</label>
                  <Input
                    value={formData.family}
                    onChange={(e) => setFormData({ ...formData, family: e.target.value })}
                    placeholder="jan"
                  />
                </div>

                <div className="grid grid-cols-2 gap-4">
                  <label className="flex items-center gap-2 cursor-pointer">
                    <Checkbox
                      checked={formData.experimental}
                      onCheckedChange={(checked) =>
                        setFormData({ ...formData, experimental: checked === true })
                      }
                    />
                    <span className="text-sm font-medium">Experimental Model</span>
                  </label>
                  <div className="grid gap-2">
                    <label className="text-sm font-medium">Required Feature Flag</label>
                    <Input
                      value={formData.requires_feature_flag}
                      onChange={(e) =>
                        setFormData({ ...formData, requires_feature_flag: e.target.value })
                      }
                      placeholder="None (Public)"
                    />
                  </div>
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">Status</label>
                  <select
                    value={formData.status}
                    onChange={(e) => setFormData({ ...formData, status: e.target.value })}
                    className="flex h-10 w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
                  >
                    <option value="">Select status</option>
                    <option value="filled">Filled</option>
                    <option value="updated">Updated</option>
                    <option value="pending">Pending</option>
                    <option value="deprecated">Deprecated</option>
                  </select>
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">Context Length (tokens)</label>
                  <Input
                    type="number"
                    value={formData.context_length ?? ""}
                    onChange={(e) =>
                      setFormData({
                        ...formData,
                        context_length: e.target.value ? parseInt(e.target.value) : undefined,
                      })
                    }
                    placeholder="e.g., 128000"
                  />
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">Tags (comma-separated)</label>
                  <Input
                    value={formData.tags}
                    onChange={(e) => setFormData({ ...formData, tags: e.target.value })}
                    placeholder="e.g., vision, reasoning, multimodal"
                  />
                  <p className="text-xs text-muted-foreground">Separate tags with commas</p>
                </div>
              </div>
            </div>

            {/* Architecture */}
            <div className="border-t pt-4">
              <h3 className="text-lg font-semibold mb-3">Architecture</h3>
              <div className="space-y-4">
                <div className="grid gap-2">
                  <label className="text-sm font-medium">Instruct Type</label>
                  <select
                    value={formData.instruct_type}
                    onChange={(e) => setFormData({ ...formData, instruct_type: e.target.value })}
                    className="flex h-10 w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
                  >
                    <option value="">Select instruct type</option>
                    {INSTRUCT_TYPES.map((type) => (
                      <option key={type} value={type}>
                        {type}
                      </option>
                    ))}
                  </select>
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">Tokenizer</label>
                  <select
                    value={formData.tokenizer}
                    onChange={(e) => setFormData({ ...formData, tokenizer: e.target.value })}
                    className="flex h-10 w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
                  >
                    <option value="">Select tokenizer</option>
                    {TOKENIZERS.map((tok) => (
                      <option key={tok} value={tok}>
                        {tok}
                      </option>
                    ))}
                  </select>
                </div>

                <div className="grid gap-2">
                  <label className="text-sm font-medium">Modality</label>
                  <Input
                    value={formData.modality}
                    onChange={(e) => setFormData({ ...formData, modality: e.target.value })}
                    placeholder="e.g., text-to-text, multimodal"
                  />
                </div>

                {/* Input Modalities */}
                <div className="grid gap-2">
                  <label className="text-sm font-medium">Input Modalities</label>
                  <div className="grid grid-cols-2 gap-2">
                    {["text", "image", "file", "audio", "video"].map((mod) => (
                      <label key={mod} className="flex items-center gap-2 cursor-pointer">
                        <Checkbox
                          checked={formData.input_modalities.includes(mod)}
                          onCheckedChange={() => toggleInputModality(mod)}
                        />
                        <span className="text-sm capitalize">{mod}</span>
                      </label>
                    ))}
                  </div>
                </div>

                {/* Output Modalities */}
                <div className="grid gap-2">
                  <label className="text-sm font-medium">Output Modalities</label>
                  <div className="grid grid-cols-2 gap-2">
                    {["text", "image", "embedding"].map((mod) => (
                      <label key={mod} className="flex items-center gap-2 cursor-pointer">
                        <Checkbox
                          checked={formData.output_modalities.includes(mod)}
                          onCheckedChange={() => toggleOutputModality(mod)}
                        />
                        <span className="text-sm capitalize">{mod}</span>
                      </label>
                    ))}
                  </div>
                </div>
              </div>
            </div>

            {/* Supported Parameters */}
            <div className="border-t pt-4">
              <h3 className="text-lg font-semibold mb-3">Supported Parameters</h3>
              <div className="space-y-4">
                {/* Available Parameters */}
                <div className="grid gap-2">
                  <label className="text-sm font-medium">Available Parameters</label>
                  <div className="grid grid-cols-2 gap-2 max-h-48 overflow-y-auto border rounded-md p-3">
                    {PARAMETER_NAMES.map((param) => (
                      <label key={param} className="flex items-center gap-2 cursor-pointer">
                        <Checkbox
                          checked={formData.param_names.includes(param)}
                          onCheckedChange={() => toggleParamName(param)}
                        />
                        <span className="text-xs">{param.replace(/_/g, " ")}</span>
                      </label>
                    ))}
                  </div>
                </div>

                {/* Default Parameter Values */}
                <div className="grid gap-2">
                  <label className="text-sm font-medium">Default Parameter Values</label>
                  <div className="grid grid-cols-3 gap-4">
                    <div className="grid gap-1">
                      <label className="text-xs text-muted-foreground">Temperature (optional)</label>
                      <div className="flex gap-1">
                        <Input
                          type="number"
                          step="0.01"
                          min="0"
                          max="2"
                          value={formData.default_temperature}
                          onChange={(e) =>
                            setFormData({ ...formData, default_temperature: e.target.value })
                          }
                          placeholder="0.7"
                          className="text-sm"
                        />
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setFormData({ ...formData, default_temperature: "" })}
                          className="px-2"
                          title="Clear value"
                        >
                          <X className="w-3 h-3" />
                        </Button>
                      </div>
                    </div>
                    <div className="grid gap-1">
                      <label className="text-xs text-muted-foreground">Top P (optional)</label>
                      <div className="flex gap-1">
                        <Input
                          type="number"
                          step="0.01"
                          min="0"
                          max="1"
                          value={formData.default_top_p}
                          onChange={(e) =>
                            setFormData({ ...formData, default_top_p: e.target.value })
                          }
                          placeholder="0.8"
                          className="text-sm"
                        />
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setFormData({ ...formData, default_top_p: "" })}
                          className="px-2"
                          title="Clear value"
                        >
                          <X className="w-3 h-3" />
                        </Button>
                      </div>
                    </div>
                    <div className="grid gap-1">
                      <label className="text-xs text-muted-foreground">Top K (optional)</label>
                      <div className="flex gap-1">
                        <Input
                          type="number"
                          step="1"
                          min="0"
                          value={formData.default_top_k}
                          onChange={(e) =>
                            setFormData({ ...formData, default_top_k: e.target.value })
                          }
                          placeholder="20"
                          className="text-sm"
                        />
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setFormData({ ...formData, default_top_k: "" })}
                          className="px-2"
                          title="Clear value"
                        >
                          <X className="w-3 h-3" />
                        </Button>
                      </div>
                    </div>
                    <div className="grid gap-1">
                      <label className="text-xs text-muted-foreground">Presence Penalty (optional)</label>
                      <div className="flex gap-1">
                        <Input
                          type="number"
                          step="0.01"
                          min="-2"
                          max="2"
                          value={formData.default_presence_penalty}
                          onChange={(e) =>
                            setFormData({ ...formData, default_presence_penalty: e.target.value })
                          }
                          placeholder="e.g., 0.0"
                          className="text-sm"
                        />
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setFormData({ ...formData, default_presence_penalty: "" })}
                          className="px-2"
                          title="Clear value"
                        >
                          <X className="w-3 h-3" />
                        </Button>
                      </div>
                    </div>
                    <div className="grid gap-1">
                      <label className="text-xs text-muted-foreground">Repetition Penalty (optional)</label>
                      <div className="flex gap-1">
                        <Input
                          type="number"
                          step="0.01"
                          min="0"
                          value={formData.default_repetition_penalty}
                          onChange={(e) =>
                            setFormData({ ...formData, default_repetition_penalty: e.target.value })
                          }
                          placeholder="1.12"
                          className="text-sm"
                        />
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setFormData({ ...formData, default_repetition_penalty: "" })}
                          className="px-2"
                          title="Clear value"
                        >
                          <X className="w-3 h-3" />
                        </Button>
                      </div>
                    </div>
                    <div className="grid gap-1">
                      <label className="text-xs text-muted-foreground">Frequency Penalty (optional)</label>
                      <div className="flex gap-1">
                        <Input
                          type="number"
                          step="0.01"
                          min="-2"
                          max="2"
                          value={formData.default_frequency_penalty}
                          onChange={(e) =>
                            setFormData({ ...formData, default_frequency_penalty: e.target.value })
                          }
                          placeholder="e.g., 0"
                          className="text-sm"
                        />
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setFormData({ ...formData, default_frequency_penalty: "" })}
                          className="px-2"
                          title="Clear value"
                        >
                          <X className="w-3 h-3" />
                        </Button>
                      </div>
                    </div>
                  </div>
                </div>
              </div>
            </div>

            {/* Capabilities */}
            <div className="border-t pt-4">
              <h3 className="text-lg font-semibold mb-3">Capabilities</h3>
              <div className="space-y-2">
                {[
                  { key: "supports_images", label: "Vision Support" },
                  { key: "supports_embeddings", label: "Embeddings Support" },
                  { key: "supports_reasoning", label: "Reasoning Support" },
                  { key: "supports_instruct", label: "Supports Instruct Backup" },
                  { key: "supports_audio", label: "Audio Support" },
                  { key: "supports_video", label: "Video Support" },
                  { key: "supports_tools", label: "Tool/Function Calling" },
                  { key: "supports_browser", label: "Browser Support" },
                ].map(({ key, label }) => (
                  <label key={key} className="flex items-center gap-2 cursor-pointer">
                    <Checkbox
                      checked={formData[key as keyof CatalogFormData] as boolean}
                      onCheckedChange={(checked) =>
                        setFormData({ ...formData, [key]: checked === true })
                      }
                    />
                    <span className="text-sm">{label}</span>
                  </label>
                ))}
              </div>
            </div>

            {/* Additional Information */}
            <div className="border-t pt-4">
              <h3 className="text-lg font-semibold mb-3">Additional Information</h3>
              <div className="space-y-4">
                <div className="grid gap-2">
                  <label className="text-sm font-medium">Notes</label>
                  <textarea
                    value={formData.notes}
                    onChange={(e) => setFormData({ ...formData, notes: e.target.value })}
                    placeholder="Add any notes about this catalog..."
                    rows={3}
                    className="flex w-full rounded-md border border-input bg-background px-3 py-2 text-sm"
                  />
                </div>

                <label className="flex items-center gap-2 cursor-pointer">
                  <Checkbox
                    checked={formData.is_moderated}
                    onCheckedChange={(checked) =>
                      setFormData({ ...formData, is_moderated: checked === true })
                    }
                  />
                  <span className="text-sm">Is Moderated</span>
                </label>
              </div>
            </div>
          </div>

          <DialogFooter className="border-t pt-4">
            <DialogClose asChild>
              <Button variant="outline">Cancel</Button>
            </DialogClose>
            <Button onClick={handleUpdate} disabled={isSubmitting}>
              {isSubmitting ? (
                <Loader2 className="w-4 h-4 animate-spin mr-2" />
              ) : null}
              Save Changes
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}

