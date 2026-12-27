/**
 * What search engines and link previews are told about a public page: its
 * address, the same page in the other languages, and a full preview card.
 *
 * The languages live at ?hl=<code> (proxy.ts), so a translation's own
 * address carries it: the canonical follows the language the page was
 * rendered in. Before 2026-12-28 every language named the plain English
 * address as the original, and no translation could be found in a search.
 *
 * openGraph and twitter are given whole: Next.js replaces the layout's
 * rather than merging, so a page that gave only a title lost its picture.
 */

import type { Metadata } from "next";

import { DEFAULT_LOCALE, LOCALE_PARAM, LOCALES, type Locale } from "@/lib/i18n/locales";
import type { Tr } from "@/lib/i18n/t";
import { SITE_NAME } from "@/lib/site";

/** The page in one language: "/pricing", "/pricing?hl=ja". */
export function localizedPath(path: string, locale: Locale): string {
  return locale === DEFAULT_LOCALE ? path : `${path}?${LOCALE_PARAM}=${locale}`;
}

/** Every language of a page, and English for a reader of any other. */
export function languageAlternates(path: string, origin = ""): Record<string, string> {
  return {
    ...Object.fromEntries(LOCALES.map((l) => [l.code, `${origin}${localizedPath(path, l.code)}`])),
    "x-default": `${origin}${path}`,
  };
}

export function pageMetadata(
  t: Tr,
  page: {
    path: string;
    /** Left out on the landing page, which keeps the layout's title. */
    title?: string;
    description?: string;
  },
): Metadata {
  const url = localizedPath(page.path, t.locale);
  // the layout's template adds the name to <title> only, not to a shared link's card
  const title =
    page.title === undefined ? t("meta.site.ogTitle", { site: SITE_NAME }) : `${page.title} — ${SITE_NAME}`;
  const description = page.description ?? t("meta.site.description", { site: SITE_NAME });
  const image = {
    url: "/landing/og.jpg",
    width: 1200,
    height: 630,
    alt: t("meta.site.ogImageAlt", { site: SITE_NAME }),
  };
  return {
    ...(page.title === undefined ? {} : { title: page.title }),
    description,
    alternates: { canonical: url, languages: languageAlternates(page.path) },
    openGraph: {
      type: "website",
      siteName: SITE_NAME,
      locale: t.intl.replace("-", "_"),
      url,
      title,
      description,
      images: [image],
    },
    twitter: { card: "summary_large_image", title, description, images: [image.url] },
  };
}
