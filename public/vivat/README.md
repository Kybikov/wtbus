# Vivat public-site assets

Manrope and Russo One font binaries are self-hosted from Google's official fonts.gstatic.com distribution. Their original SIL Open Font License texts are included alongside the binaries. No third-party photos or vehicle models are shipped.

The vehicle scene is original procedural geometry in `components/vivat-scene.tsx`, inspired by high-roof Volkswagen Crafter / Mercedes-Benz Sprinter passenger conversions. It is an illustration, not manufacturer CAD, a certified vehicle specification or the vehicle's authoritative seat plan.

Performance design: Three.js and rounded-box geometry load only in the client and when the scene approaches the viewport. Save-Data users opt in. Pixel ratio is capped at 1.25 on narrow screens and 1.6 otherwise, adapting to 1 after slow frames. There are no realtime shadows or postprocessing. A small generated shadow texture replaces shadow maps. Animation renders on demand while damping pointer/scroll/manual rotation; it stops at rest, offscreen and in hidden tabs. Reduced-motion suppresses pointer/scroll motion. Renderer, geometry, materials and textures are disposed on replacement/unmount. A typography fallback remains available without WebGL. Search never depends on scene readiness.
