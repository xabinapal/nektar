import { PUBLIC_CLOUDFLARE_COOKIE } from "astro:env/client";

export const consentEnabled = import.meta.env.PUBLIC_ENABLE_CONSENT === "true";

const base = import.meta.env.BASE_URL.replace(/\/$/, "");
export const cookiePath = `${base}/`;
// Project pages can also see root cookies, so give each path its own name.
export const consentCookieName = `nektar_consent${base.replaceAll("/", "_")}`;

const cloudflareCookie = {
  category: "necessary",
  service: "Cloudflare",
  name: "cf_clearance",
  purpose: "Remember the result of a browser security check",
  duration: "Up to 1 year",
} as const;

/** Inventory shared by the consent dialog and project privacy documentation. */
export const cookieTechnologies = [
  {
    category: "necessary",
    service: "This website",
    name: consentCookieName,
    purpose: "Remember consent preferences",
    duration: "12 months",
  },
  ...(PUBLIC_CLOUDFLARE_COOKIE ? [cloudflareCookie] : []),
  {
    category: "analytics",
    service: "Google Analytics 4",
    name: "_ga, _ga_*",
    purpose: "Count visits to each page",
    duration: "Up to 2 years",
  },
] as const;

export const consentCategories = {
  necessary: { enabled: true, readOnly: true },
  analytics: { enabled: false },
};

function cookieTable(
  category: (typeof cookieTechnologies)[number]["category"],
) {
  return {
    headers: {
      service: "Service",
      name: "Cookie",
      purpose: "Purpose",
      duration: "Duration",
    },
    body: cookieTechnologies
      .filter((item) => item.category === category)
      .map(({ service, name, purpose, duration }) => ({
        service,
        name,
        purpose,
        duration,
      })),
  };
}

export const consentLanguage = {
  default: "en",
  translations: {
    en: {
      consentModal: {
        title: "Cookie preferences",
        description:
          "We use necessary cookies by default and optional cookies only with your consent. Select Configure to see what each cookie does.",
        acceptAllBtn: "Accept all",
        acceptNecessaryBtn: "Reject optional",
        showPreferencesBtn: "Configure",
      },
      preferencesModal: {
        title: "Cookie preferences",
        acceptAllBtn: "Accept all",
        acceptNecessaryBtn: "Reject optional",
        savePreferencesBtn: "Save",
        closeIconLabel: "Close",
        sections: [
          {
            title: "Necessary",
            description: PUBLIC_CLOUDFLARE_COOKIE
              ? "We remember your choices. Cloudflare may also set a cookie to protect the site from bots."
              : "This cookie saves your choice for your next visit.",
            linkedCategory: "necessary",
            cookieTable: {
              caption: "Necessary cookies",
              ...cookieTable("necessary"),
            },
          },
          {
            title: "Analytics",
            description: "Google Analytics shows us which pages people visit.",
            linkedCategory: "analytics",
            cookieTable: {
              caption: "Analytics cookies",
              ...cookieTable("analytics"),
            },
          },
        ],
      },
    },
  },
};
