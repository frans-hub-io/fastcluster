/** Loads another page of this site, so that nothing of the signed-out page stays. */
export function loadPage(path: string): void {
  window.location.assign(path);
}
