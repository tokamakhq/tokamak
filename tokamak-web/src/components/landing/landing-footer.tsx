const SOCIALS = [
  { src: "/images/social-github.svg", alt: "GitHub", href: "https://github.com/tokamakhq/tokamak", imgClass: "size-4 object-contain" },
];

export function LandingFooter() {
  return (
    <footer className="relative w-full bg-[#030302] overflow-hidden rounded-[24px] shrink-0">
      {/* Paper texture overlay */}
      <div
        className="absolute inset-0 mix-blend-screen opacity-40 pointer-events-none"
        style={{ backgroundImage: "url(/images/paper-texture.png)", backgroundSize: "1192px 843px", backgroundRepeat: "repeat" }}
      />
      <div className="relative max-w-[1400px] mx-auto p-5 flex flex-col md:flex-row items-center justify-between gap-4">
        <p className="font-light text-[13px] md:text-[14px] text-white/80 text-center md:text-left">
          Tokamak is open source under the Apache License 2.0.{" "}
          <span className="block md:inline">© {new Date().getFullYear()} Tokamak contributors.</span>
        </p>
        <div className="flex items-center gap-3 shrink-0">
          {SOCIALS.map(({ src, alt, href, imgClass }) => (
            <a
              key={alt}
              href={href}
              target="_blank"
              rel="noopener noreferrer"
              aria-label={alt}
              className="flex items-center justify-center size-6 rounded-[8px] hover:opacity-70 transition-opacity"
            >
              <img src={src} alt={alt} className={imgClass} />
            </a>
          ))}
        </div>
      </div>
    </footer>
  );
}
