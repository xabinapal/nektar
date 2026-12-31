const menu = document.querySelector<HTMLButtonElement>(".mast .menu");
const links = document.getElementById("primary");

if (menu && links) {
  let scrollY = 0;
  const setOpen = (open: boolean) => {
    if (menu.ariaExpanded === String(open)) return;
    menu.ariaExpanded = String(open);
    menu.ariaLabel = open ? "Close menu" : "Open menu";

    // Mobile Safari can scroll the page even with overflow hidden.
    const root = document.documentElement;
    if (open) {
      scrollY = window.scrollY;
      document.body.style.top = `${-scrollY}px`;
      root.classList.add("menu-locked");
    } else {
      root.classList.remove("menu-locked");
      document.body.style.removeProperty("top");
      window.scrollTo({ top: scrollY, behavior: "instant" });
    }
  };

  const close = () => setOpen(false);
  menu.addEventListener("click", (event) => {
    const open = menu.ariaExpanded !== "true";
    setOpen(open);
    if (open && !event.detail) links.querySelector("a")?.focus();
  });
  links.addEventListener("auxclick", (event) => {
    if (event.button === 1) setTimeout(close, 0);
  });
  window.addEventListener("click", (event) => {
    if (!menu.contains(event.target as Node)) close();
  });
  window.addEventListener("focusin", (event) => {
    const target = event.target as Node;
    if (!menu.contains(target) && !links.contains(target)) close();
  });
  window.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && menu.ariaExpanded === "true") {
      close();
      menu.focus();
    }
  });
  window.addEventListener("resize", close);
  menu.disabled = false;
  document.documentElement.classList.add("has-nav");
}
