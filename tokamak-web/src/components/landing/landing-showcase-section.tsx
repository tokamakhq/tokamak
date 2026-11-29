import { useEffect, useState } from "react";

const REDUCED_MOTION_QUERY = "(prefers-reduced-motion: reduce)";

export function LandingShowcaseSection({ className = "" }: { className?: string }) {
  // Respect the OS "reduce motion" setting (also what data-saver users tend to
  // enable): skip the autoplaying hero video entirely and show the static
  // poster instead, so those visitors never pay for the video download.
  const [motionOk, setMotionOk] = useState(
    () =>
      typeof window === "undefined" ||
      !window.matchMedia(REDUCED_MOTION_QUERY).matches,
  );

  // Keep in sync if the user toggles the setting while the tab is open.
  useEffect(() => {
    const mq = window.matchMedia(REDUCED_MOTION_QUERY);
    const update = () => setMotionOk(!mq.matches);
    mq.addEventListener("change", update);
    return () => mq.removeEventListener("change", update);
  }, []);

  return (
    <div
      className={`relative w-full flex-1 min-h-0 md:self-stretch md:flex-[1_0_0] md:min-w-[50%] md:max-w-[50%] rounded-[24px] overflow-hidden [@media(max-height:799px)]:min-h-[300px] ${className}`}
    >
      {motionOk ? (
        <video
          className="absolute inset-0 size-full object-cover"
          poster="/images/hero-map.png"
          autoPlay
          loop
          muted
          playsInline
          preload="metadata"
        >
          <source src="/images/hero-map.webm" type="video/webm" />
        </video>
      ) : (
        <img
          className="absolute inset-0 size-full object-cover"
          src="/images/hero-map.png"
          alt=""
        />
      )}
    </div>
  );
}
