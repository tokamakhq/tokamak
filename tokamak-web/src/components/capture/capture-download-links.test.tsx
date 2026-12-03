import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import { downloadLinkKind } from "@/services/capture-service";
import { ExportFileDownload } from "./capture-exports-page";
import { RawRecordLink } from "./capture-record-drawer";

// A capture download link is offered three ways: a served route is a button
// that fetches with the token, an absolute presigned URL is a plain anchor,
// and anything else (a relative link that failed the served-route check)
// gets no link at all, since it would resolve against the web app.

const served = "v1/admin/active-org/captures/exports/cex_a/files/data/part-00000.jsonl.gz";
const servedRaw = "v1/admin/active-org/captures/records/exec_1/raw";
const presigned = "https://bucket.s3.amazonaws.com/x?X-Amz-Signature=abc";
const invalid = [
  "v1/me/captures/exports/cex_a/files/%2e%2e/%2e%2e/admin/users",
  "v1/admin/users",
  "exports/part.jsonl",
  "/v1/x",
  "//evil.example/x",
  "javascript:alert(1)",
  "data:text/html,x",
];

describe("downloadLinkKind", () => {
  it("separates served, presigned and unavailable links", () => {
    expect(downloadLinkKind(served)).toBe("served");
    expect(downloadLinkKind(servedRaw)).toBe("served");
    expect(downloadLinkKind(presigned)).toBe("presigned");
    expect(downloadLinkKind("http://minio:9000/b/k?sig=1")).toBe("presigned");
    for (const u of invalid) expect(downloadLinkKind(u)).toBe("unavailable");
    expect(downloadLinkKind("")).toBe("unavailable");
    expect(downloadLinkKind(undefined)).toBe("unavailable");
  });
});

describe("ExportFileDownload", () => {
  it("renders a fetch button for a served route, not an anchor", () => {
    const html = renderToStaticMarkup(<ExportFileDownload url={served} name="data/part-00000.jsonl.gz" />);
    expect(html).toContain("<button");
    expect(html).not.toContain("<a ");
  });

  it("renders a plain anchor for a presigned URL", () => {
    const html = renderToStaticMarkup(<ExportFileDownload url={presigned} name="x" />);
    expect(html).toContain('href="https://bucket.s3.amazonaws.com/x?X-Amz-Signature=abc"');
  });

  it("renders no link for anything else", () => {
    for (const u of invalid) {
      const html = renderToStaticMarkup(<ExportFileDownload url={u} name="x" />);
      expect(html).toContain("Download unavailable");
      expect(html).not.toContain("href=");
      expect(html).not.toContain("<button");
    }
  });
});

describe("RawRecordLink", () => {
  it("renders a fetch button for the served raw route", () => {
    const html = renderToStaticMarkup(<RawRecordLink url={servedRaw} name="exec_1.json" />);
    expect(html).toContain("<button");
    expect(html).not.toContain("href=");
  });

  it("renders a plain anchor for a presigned URL", () => {
    const html = renderToStaticMarkup(<RawRecordLink url={presigned} name="exec_1.json" />);
    expect(html).toContain("Open raw JSON");
    expect(html).toContain(`href="${presigned.replace("&", "&amp;")}"`);
  });

  it("renders no link for an invalid value and nothing for an empty one", () => {
    for (const u of invalid) {
      const html = renderToStaticMarkup(<RawRecordLink url={u} name="exec_1.json" />);
      expect(html).toContain("Download unavailable");
      expect(html).not.toContain("href=");
    }
    expect(renderToStaticMarkup(<RawRecordLink url="" name="x" />)).toBe("");
  });
});
