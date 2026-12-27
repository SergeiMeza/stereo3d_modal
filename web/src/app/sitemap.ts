/**
 * /sitemap.xml — only the public, indexable pages, one entry per language
 * (lib/seo.ts), each naming the others. App routes are session-gated and
 * disallowed in robots.ts. No lastModified: the build's date said every
 * page changed on every deploy, which teaches search engines to ignore it.
 */

import type { MetadataRoute } from "next";

import { DEVICE_PAGES } from "@/lib/devices";
import { LOCALES } from "@/lib/i18n/locales";
import { languageAlternates, localizedPath } from "@/lib/seo";
import { SITE_URL } from "@/lib/site";

const TRANSLATED = [
  "/",
  "/pricing",
  "/plans",
  // WEB-02: the introduction the Spatial Video Studio apps open
  "/app",
  // the headset app's own introduction, with spatial samples
  "/vision-pro",
  ...DEVICE_PAGES.map((d) => `/devices/${d.slug}`),
];

const ENGLISH_ONLY = ["/privacy", "/terms"];

export default function sitemap(): MetadataRoute.Sitemap {
  return [
    ...TRANSLATED.flatMap((path) =>
      LOCALES.map((l) => ({
        url: `${SITE_URL}${localizedPath(path, l.code)}`,
        alternates: { languages: languageAlternates(path, SITE_URL) },
      })),
    ),
    ...ENGLISH_ONLY.map((path) => ({ url: `${SITE_URL}${path}` })),
  ];
}
