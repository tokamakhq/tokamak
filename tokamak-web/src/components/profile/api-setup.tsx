import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import { Button, Label } from "@tokamak/ui";
import { CodeBlock } from "@/components/common/code-block";
import { fetchJsonWithAuth } from "@/lib/api-client";
import { apiOrigin, apiUrl } from "@/lib/api-origin";

type Model = { id: string; model_display_name?: string };

export function ApiSetup({ organizationName }: { organizationName: string }) {
  const [catalog, setCatalog] = useState<Model[] | null>(null);
  const [failed, setFailed] = useState(false);
  const [retry, setRetry] = useState(0);
  const [choice, setChoice] = useState("");
  useEffect(() => {
    let alive = true;
    fetchJsonWithAuth<{ data: Model[] }>(apiUrl("v1/models"))
      .then((response) => {
        if (alive) {
          setCatalog(response.data ?? []);
          setFailed(false);
        }
      })
      .catch(() => {
        if (alive) setFailed(true);
      });
    return () => {
      alive = false;
    };
  }, [retry]);
  const model = catalog?.find((m) => m.id === choice)?.id ?? catalog?.[0]?.id;
  // Examples always use placeholders; one-time secrets never enter reusable snippets.
  const body = JSON.stringify({
    model: model ?? "MODEL_ID",
    messages: [{ role: "user", content: "Hello" }],
    max_tokens: 32,
  });
  return (
    <section aria-label="Connect an application" className="min-w-0 space-y-4">
      <div>
        <h2 className="font-semibold">Connect an application</h2>
        <p className="text-sm text-muted-foreground">
          Model catalog for {organizationName}. A created key still needs an
          active payer, model access and sufficient credit for paid requests.
          Running an example is your choice and may consume credit.
        </p>
      </div>
      <div>
        <p className="text-sm font-medium">API base URL for SDKs</p>
        <code className="break-all text-sm">{apiUrl("v1")}</code>
      </div>
      {failed ? (
        <p role="alert">
          Models could not be loaded.{" "}
          <Button variant="link" onClick={() => setRetry((n) => n + 1)}>
            Retry model catalog
          </Button>
        </p>
      ) : catalog === null ? (
        <p role="status">Checking available models…</p>
      ) : catalog.length === 0 ? (
        <p role="status">
          No models are available in this organization. Ask the deployment
          operator to configure a model, then retry.{" "}
          <Button variant="link" onClick={() => setRetry((n) => n + 1)}>
            Refresh models
          </Button>
        </p>
      ) : (
        <div className="space-y-1">
          <Label htmlFor="setup-model">Available model</Label>
          <select
            id="setup-model"
            className="h-10 w-full min-w-0 rounded-md border bg-background px-3 text-sm"
            value={model}
            onChange={(e) => setChoice(e.target.value)}
          >
            {catalog.map((m) => (
              <option key={m.id} value={m.id}>
                {m.model_display_name ?? m.id}
              </option>
            ))}
          </select>
        </div>
      )}
      <details open={Boolean(model)}>
        <summary className="cursor-pointer text-sm font-medium">
          cURL example (macOS / Linux)
        </summary>
        <div className="mt-2 min-w-0">
          <CodeBlock>{`export TOKAMAK_API_KEY='YOUR_API_KEY'\ncurl '${apiUrl("v1/chat/completions")}' \\\n  -H "Authorization: Bearer $TOKAMAK_API_KEY" \\\n  -H 'Content-Type: application/json' \\\n  -d '${body.replaceAll("'", "'\\''")}'`}</CodeBlock>
        </div>
      </details>
      <details>
        <summary className="cursor-pointer text-sm font-medium">
          Python SDK example
        </summary>
        <div className="mt-2 min-w-0">
          <CodeBlock>{`import os\nfrom openai import OpenAI\n\nclient = OpenAI(\n    base_url=${JSON.stringify(apiUrl("v1"))},\n    api_key=os.environ["TOKAMAK_API_KEY"],\n)\nresponse = client.chat.completions.create(\n    model=${JSON.stringify(model ?? "MODEL_ID")},\n    messages=[{"role": "user", "content": "Hello"}],\n    max_tokens=32,\n)\nprint(response.choices[0].message.content)`}</CodeBlock>
        </div>
      </details>
      <p className="text-sm">
        For the Tokamak CLI, authenticate to{" "}
        <code className="break-all">{apiOrigin()}</code>.{" "}
        <Link to="/cli" className="underline">
          Open the setup guide
        </Link>
        . After a request,{" "}
        <Link to="/analytics" search={{ scope: "me" }} className="underline">
          check your usage
        </Link>
        .
      </p>
    </section>
  );
}
