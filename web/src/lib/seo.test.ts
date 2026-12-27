import { describe, expect, it } from "vitest";

import sitemap from "@/app/sitemap";
import { messagesFor } from "@/lib/i18n/catalogs";
import { LOCALES } from "@/lib/i18n/locales";
import { makeTr } from "@/lib/i18n/t";

import { pageMetadata } from "./seo";

describe("what search engines are told", () => {
  it("names each language's own address, and the other ten beside it", () => {
    for (const { code } of LOCALES) {
      const meta = pageMetadata(makeTr(code, messagesFor(code)), { path: "/pricing", title: "x", description: "y" });
      const own = code === "en" ? "/pricing" : `/pricing?hl=${code}`;
      expect(meta.alternates?.canonical).toBe(own);
      expect(meta.openGraph?.url).toBe(own);
      expect(meta.openGraph?.title).toBe("x — Spatial Video Studio");
      const languages = meta.alternates?.languages as Record<string, string>;
      expect(languages[code]).toBe(own);
      expect(languages["x-default"]).toBe("/pricing");
      expect(Object.keys(languages)).toHaveLength(LOCALES.length + 1);
    }
  });

  it("gives every page a preview picture, and the landing page the site's title", () => {
    const meta = pageMetadata(makeTr("en", messagesFor("en")), { path: "/" });
    expect(meta.title).toBeUndefined();
    expect(meta.openGraph?.images).toMatchObject([{ url: "/landing/og.jpg" }]);
    expect(meta.twitter).toMatchObject({ card: "summary_large_image", images: ["/landing/og.jpg"] });
  });

  it("lists every language of the public pages once, and no page behind sign-in", () => {
    const urls = sitemap().map((e) => e.url);
    expect(new Set(urls).size).toBe(urls.length);
    expect(urls).toContain("https://www.stereo3d.studio/");
    expect(urls).toContain("https://www.stereo3d.studio/?hl=ja");
    expect(urls).toContain("https://www.stereo3d.studio/devices/meta-quest?hl=de");
    expect(urls.filter((u) => /terms|privacy/.test(u))).toHaveLength(2);
    expect(urls.filter((u) => /projects|account|signin|\/p\//.test(u))).toEqual([]);
  });
});
