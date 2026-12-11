// Vite plugin that adds a Content-Security-Policy <meta> tag to every HTML
// file of the SvelteKit build output.
//
// The policy is part of the HTML, so the byte-by-byte verification of the
// web app also covers it. Inline scripts (the theme script in app.html,
// SvelteKit's bootstrap script, and the SRI import map) are allowed by their
// hashes, which are computed from the final HTML. The plugin must therefore
// run after the SRI plugin.
//
// Browsers ignore frame-ancestors in <meta> policies. It is set as a
// response header in static/_headers instead.

import { createHash } from 'node:crypto';
import { readdir, readFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import type { Plugin, ResolvedConfig } from 'vite';

// The Privatemode client fetches the manifest from this CDN.
const cdnOrigin = 'https://cdn.confidential.cloud';
const defaultAPIOrigin = 'https://api.privatemode.ai';

// Hosts Clerk needs besides its Frontend API.
// https://clerk.com/docs/guides/secure/best-practices/csp-headers
const clerkBotProtection = 'https://challenges.cloudflare.com';
const clerkFraudProtection = 'https://*.protect.clerk.com';

// A Clerk publishable key is "pk_<env>_" followed by the base64-encoded
// Frontend API host with a trailing "$".
function clerkFrontendAPIOrigin(publishableKey: string): string {
  const encoded = publishableKey.split('_')[2] ?? '';
  const host = Buffer.from(encoded, 'base64').toString().replace(/\$$/, '');
  return `https://${host}`;
}

function buildPolicy(env: Record<string, string>, scriptHashes: string[]) {
  const scriptSrc = ["'self'", "'wasm-unsafe-eval'", ...scriptHashes];
  const connectSrc = [
    "'self'",
    env.VITE_PRIVATEMODE_URL
      ? new URL(env.VITE_PRIVATEMODE_URL).origin
      : defaultAPIOrigin,
    cdnOrigin,
  ];
  const frameSrc: string[] = [];

  if (env.VITE_WASM_URL) {
    connectSrc.push(new URL(env.VITE_WASM_URL).origin);
  }

  if (env.VITE_CLERK_PUBLISHABLE_KEY) {
    const fapi = clerkFrontendAPIOrigin(env.VITE_CLERK_PUBLISHABLE_KEY);
    scriptSrc.push(fapi, clerkBotProtection, clerkFraudProtection);
    // Clerk's fraud protection hosts are also served on ports other than 443.
    connectSrc.push(fapi, `${clerkFraudProtection}:*`);
    frameSrc.push(clerkBotProtection, clerkFraudProtection);
  }

  const directives: Record<string, string[]> = {
    'default-src': ["'self'"],
    'script-src': scriptSrc,
    // Svelte transitions and Clerk inject styles at runtime.
    'style-src': ["'self'", "'unsafe-inline'"],
    // Markdown in messages may reference images on any host.
    'img-src': ["'self'", 'https:', 'data:', 'blob:'],
    'connect-src': [...new Set(connectSrc)],
    'worker-src': ["'self'", 'blob:'],
    'frame-src': frameSrc.length > 0 ? frameSrc : ["'none'"],
    'object-src': ["'none'"],
    'base-uri': ["'none'"],
    'form-action': ["'self'"],
  };

  return Object.entries(directives)
    .map(([name, values]) => `${name} ${values.join(' ')}`)
    .join('; ');
}

function inlineScriptHashes(html: string): string[] {
  const hashes = new Set<string>();
  for (const [, attrs, body] of html.matchAll(
    /<script\b([^>]*)>([\s\S]*?)<\/script>/g,
  )) {
    if (/\bsrc=/.test(attrs!)) continue;
    const hash = createHash('sha256').update(body!).digest('base64');
    hashes.add(`'sha256-${hash}'`);
  }
  return [...hashes].sort();
}

async function patchBuildFiles(
  buildDir: string,
  env: Record<string, string>,
): Promise<void> {
  const htmlFiles = (await readdir(buildDir))
    .filter((f) => f.endsWith('.html'))
    .map((f) => join(buildDir, f));

  for (const htmlFile of htmlFiles) {
    let html = await readFile(htmlFile, 'utf-8');

    // Strip an existing policy (idempotency).
    html = html.replace(
      /[ \t]*<meta http-equiv="Content-Security-Policy"[^>]*>\n?/,
      '',
    );

    const policy = buildPolicy(env, inlineScriptHashes(html));
    // A <meta> policy only applies to content after it, so it goes first.
    html = html.replace(
      /(<head[^>]*>\n)/,
      `$1\t<meta http-equiv="Content-Security-Policy" content="${policy}">\n`,
    );

    await writeFile(htmlFile, html);
  }

  console.log(`CSP: ${htmlFiles.length} HTML files patched`);
}

export function cspPlugin(): Plugin {
  let config: ResolvedConfig;

  return {
    name: 'sveltekit-csp',
    apply: 'build',
    enforce: 'post',

    configResolved(resolvedConfig: ResolvedConfig) {
      config = resolvedConfig;
    },

    buildApp: {
      order: 'post',
      async handler() {
        await patchBuildFiles(join(config.root, 'build'), config.env);
      },
    },
  };
}
