import { useCaptureAccess } from "@/components/capture/capture-access";
import { useLoaded } from "@/components/people/people-data";
import { captureService, type CaptureMode } from "@/services/capture-service";

/**
 * The organization's capture mode, for the org admins who may read it
 * (capture-settings is org.admin). null while unknown or for anyone else; the
 * feature being off reads as "off".
 */
export function useOrgCaptureMode(): { mode: CaptureMode | null; isAdmin: boolean; enabled: boolean } {
  const access = useCaptureAccess();
  const readable = access.ready && access.isAdmin && access.enabled;
  const overview = useLoaded(() => captureService.getOverview(), [access.orgId], readable && Boolean(access.orgId));
  let mode: CaptureMode | null = null;
  if (access.ready && access.isAdmin && !access.enabled && access.featuresError === null) mode = "off";
  else if (overview.data) mode = overview.data.feature_enabled ? overview.data.settings.mode : "off";
  return { mode, isAdmin: access.ready && access.isAdmin, enabled: access.enabled };
}
