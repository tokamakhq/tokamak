import { useState } from "react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  toast,
} from "@tokamak/ui";

import { captureService } from "@/services/capture-service";
import { errorMessage } from "./capture-access";

// Purge: deletes captured records, their objects and prompt blocks in a date
// range. Irreversible and audit-logged, so the range is explicit and the
// admin types "purge" to confirm. With a userId it deletes only that
// principal's records (an agent's, from its page).

const CONFIRM = "purge";

export function PurgeDialog({ open, onOpenChange, onPurged, userId, subject }: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onPurged: () => void;
  /** Purge only this principal's records. */
  userId?: string;
  /** Whose records, in words (an agent's name). */
  subject?: string;
}) {
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const valid = Boolean(from && to && from <= to);

  const run = async () => {
    setBusy(true);
    try {
      const start = new Date(`${from}T00:00:00`);
      const end = new Date(`${to}T00:00:00`);
      end.setDate(end.getDate() + 1);
      const deleted = await captureService.purge(start.toISOString(), end.toISOString(), userId);
      toast.success(`Purged ${deleted.toLocaleString("en-US")} records`);
      onOpenChange(false);
      setTyped("");
      onPurged();
    } catch (err) {
      toast.error(errorMessage(err, "The purge failed."));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{subject ? `Purge ${subject}'s captured data` : "Purge captured data"}</DialogTitle>
          <DialogDescription>
            {subject
              ? `Deletes every record ${subject} produced between these days (inclusive, your local time) and its stored object. Other people's records are untouched. This cannot be undone and is audit-logged.`
              : "Deletes every captured record, its stored object and its prompt blocks between these days (inclusive, your local time). This cannot be undone and is audit-logged."}
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          <div className="grid grid-cols-2 gap-2">
            <div className="space-y-1">
              <Label htmlFor="purge-from">From</Label>
              <Input id="purge-from" type="date" value={from} onChange={(e) => setFrom(e.target.value)} />
            </div>
            <div className="space-y-1">
              <Label htmlFor="purge-to">To</Label>
              <Input id="purge-to" type="date" value={to} onChange={(e) => setTo(e.target.value)} />
            </div>
          </div>
          {from && to && !valid ? <p className="text-xs text-destructive">The start must be on or before the end.</p> : null}
          <div className="space-y-1">
            <Label htmlFor="purge-confirm">Type <code className="font-mono">{CONFIRM}</code> to confirm</Label>
            <Input id="purge-confirm" value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" />
          </div>
        </div>
        <DialogFooter>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>Cancel</Button>
          <Button variant="destructive" disabled={!valid || typed.trim() !== CONFIRM || busy} onClick={() => void run()}>{busy ? "Purging…" : "Purge data"}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
