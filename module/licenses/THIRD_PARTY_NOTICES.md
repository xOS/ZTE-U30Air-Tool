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

This module uses the MIT-licensed Go SQLite bindings, the associated Go SQLite engine and julianday. Their licenses are included.

The bundled `lpac` uses [lpac v2.3.0 source](https://github.com/estkme-group/lpac/tree/v2.3.0) with the APDU stdio correction in `scripts/build-lpac.sh`. The corresponding AGPL, LGPL, and cJSON MIT notices are included. This executable uses the console's APDU and HTTP transports.

## Wi-Fi relay DHCP

The following libraries are included in the Go executable for DHCP packet handling.

### github.com/insomniacslk/dhcp v0.0.0-20261014062924-c6bb46ad3f3a

~~~
BSD 3-Clause License

Copyright (c) 2018, Andrea Barberio
All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:

* Redistributions of source code must retain the above copyright notice, this
  list of conditions and the following disclaimer.

* Redistributions in binary form must reproduce the above copyright notice,
  this list of conditions and the following disclaimer in the documentation
  and/or other materials provided with the distribution.

* Neither the name of the copyright holder nor the names of its
  contributors may be used to endorse or promote products derived from
  this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE
DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE LIABLE
FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR
SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER
CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY,
OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
~~~

### github.com/josharian/native v1.1.0

~~~
Copyright 2020 Josh Bleecher Snyder

Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated documentation files (the "Software"), to deal in the Software without restriction, including without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
~~~

### github.com/pierrec/lz4/v4 v4.1.14

~~~
Copyright (c) 2015, Pierre Curto
All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:

* Redistributions of source code must retain the above copyright notice, this
  list of conditions and the following disclaimer.

* Redistributions in binary form must reproduce the above copyright notice,
  this list of conditions and the following disclaimer in the documentation
  and/or other materials provided with the distribution.

* Neither the name of xxHash nor the names of its
  contributors may be used to endorse or promote products derived from
  this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE
DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE LIABLE
FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR
SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER
CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY,
OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
~~~

### github.com/u-root/uio v0.0.0-20230220225925-ffce2a382923

~~~
BSD 3-Clause License

Copyright (c) 2012-2021, u-root Authors
All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:

* Redistributions of source code must retain the above copyright notice, this
  list of conditions and the following disclaimer.

* Redistributions in binary form must reproduce the above copyright notice,
  this list of conditions and the following disclaimer in the documentation
  and/or other materials provided with the distribution.

* Neither the name of the copyright holder nor the names of its
  contributors may be used to endorse or promote products derived from
  this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE
DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE LIABLE
FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR
SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER
CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY,
OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
~~~

## External USB modem

### github.com/warthog618/sms v0.3.0

~~~
The MIT License (MIT)

Copyright (c) 2018 Kent Gibson

Permission is hereby granted, free of charge, to any person obtaining a copy of
this software and associated documentation files (the "Software"), to deal in
the Software without restriction, including without limitation the rights to
use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of
the Software, and to permit persons to whom the Software is furnished to do so,
subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS
FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR
COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN
CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
~~~

### github.com/mdlayher/packet v1.1.2

~~~
# MIT License

Copyright (C) 2022 Matt Layher

Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated documentation files (the "Software"), to deal in the Software without restriction, including without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
~~~

### github.com/mdlayher/socket v0.4.1

~~~
# MIT License

Copyright (C) 2021 Matt Layher

Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated documentation files (the "Software"), to deal in the Software without restriction, including without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
~~~
