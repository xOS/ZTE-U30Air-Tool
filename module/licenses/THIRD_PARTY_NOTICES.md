# Design and glass implementation notices

The bundled ARM64 `tailscale` and `tailscaled` binaries are from the official Tailscale 1.104.7 static package. The BSD 3-Clause license is included as Tailscale-BSD-3-Clause.txt.

Color role reference: https://m3.material.io/ (Material Design 3).
Layout reference: https://gpui.rs/examples/ . GPUI is a native framework; the browser interface remains Rust/WASM.

Glass references used in this implementation:
- https://github.com/xiaojiaenen/liquid-glass : MIT as declared in its README/package.json. The convex-squircle Snell curve, normalized displacement and fixed-angle specular lighting from src/lib/displacementMap.ts are adapted to Rust/WASM. The upstream file credits Bhavya-Goswami/liquid-glass. Component bezel/thickness/strength presets follow its TabBar, Sidebar, Sheet and Select. No React runtime is bundled. The center-blur/rim-mask composition and size caches are local power/readability adaptations.
- https://github.com/LGOS-Studio/LiquidGlass : MIT; border lighting and frosted fallback CSS adapted for these controls. Copyright (c) 2026 SYSTEM-NTDEV-PRO / LGOS Studio. Full license included as LGOS-LiquidGlass-MIT.txt.

The Rust glass module uses Snell refraction and generates maps only when the floating control size changes. It does not add an animation loop or mouse tracking. Safari/Firefox and reduced-motion mode use the CSS fallback.

Material baseline token values: Copyright 2023 Google LLC, Apache-2.0. Source: material-components/material-web, tokens/versions/v0_192. Full license included. Color role mappings follow M3 Color roles and Static baseline documentation, not the website home page artwork.

Interface icons: Google Material Symbols Rounded, 20/24 dp optical sizes, weight 400, grade 0, FILL 0/1 variants for navigation selection. Copyright Google LLC, Apache-2.0 (full Apache license included). Individual pinned commit, URLs and SHA-256 checksums are in rust/ui/src/app/material-symbols/provenance.json. Embedded SVG paths are rendered by Rust/WASM; no icon font or external runtime requests.

The embedded SSH and Wi-Fi QR features use golang.org/x/crypto, golang.org/x/sys, github.com/creack/pty, and github.com/skip2/go-qrcode. Their license texts are included in this directory.

SFTP uses github.com/pkg/sftp v1.13.12 and its dependency github.com/kr/fs v0.1.0. The included license texts are pkg-sftp-LICENSE.txt and kr-fs-LICENSE.txt.

Country calling codes and dialed number normalization use github.com/nyaruka/phonenumbers/v2 v2.0.16 and google.golang.org/protobuf v1.36.11. Their license texts are included as phonenumbers.LICENSE and protobuf.LICENSE.

The bundled `openlist` is the unmodified Android ARM64 binary from the [official OpenList v4.2.10 release](https://github.com/OpenListTeam/OpenList/releases/tag/v4.2.10). The release asset `openlist-android-arm64.tar.gz` has SHA-256 `6ffd22d4628f1f85aab09586dac83a57c905e95407e0f552207b48c5cd5126e7`. OpenList is licensed under AGPL version 3. The license text is included as OpenList-AGPL-3.0.txt. The [corresponding source and build scripts](https://github.com/OpenListTeam/OpenList/archive/refs/tags/v4.2.10.tar.gz) are available from the upstream repository.

The U30 Air Goform and AT protocol adapters reference the public UFI-TOOLS project and the device's stock WebUI. This module uses the MIT-licensed Go SQLite bindings, the associated Go SQLite engine and julianday. Their licenses are included.
