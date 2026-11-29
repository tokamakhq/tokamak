import { quoteMcpShellArgument } from "@/lib/mcp-command";

/** The one-line Claude Code command that connects a standard MCP client. */
export function mcpAddCommand(endpoint: string): string {
  return `claude mcp add --transport http tokamak ${quoteMcpShellArgument(endpoint)}`;
}
