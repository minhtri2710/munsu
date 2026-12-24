// How a spec finds its way in the workspace: the tab on screen, a page and an agent, each reached as
// a person does on a phone and on a desktop.
export const tab = (page) => page.locator(".tab-body:not([hidden])");

const phone = (info) => info.project.name === "phone";
const side = (page) => page.getByRole("navigation", { name: "Workbench" });

// openPage opens one of the workspace's pages from its navigation. On a phone that is the bottom
// bar, or the list under More, both on the task list; on a desktop the tree's foot, or the palette.
export async function openPage(page, info, name) {
  if (!phone(info)) {
    const item = side(page).getByRole("button", { name, exact: true });
    if (await item.count()) return item.click();
    await side(page).getByRole("button", { name: /^Go to/ }).click();
    const palette = page.getByRole("dialog", { name: "Go to" });
    await palette.getByRole("combobox").fill(name);
    return palette.getByRole("option", { name, exact: true }).click();
  }
  await toTasks(page);
  const bar = page.getByRole("navigation", { name: "Sections" });
  const item = bar.getByRole("button", { name: new RegExp("^" + name) });
  if (await item.count()) return item.click();
  await bar.getByRole("button", { name: "More" }).click();
  await page.getByRole("dialog", { name: "More" }).getByRole("button", { name, exact: true }).click();
}

// toTasks goes back to a phone's task list when a tab covers it.
export async function toTasks(page) {
  const back = page.getByRole("button", { name: "Back", exact: true });
  const bar = page.getByRole("navigation", { name: "Sections" });
  if (await bar.count()) await bar.getByRole("button", { name: /^Tasks/ }).click();
  else await back.click();
}

// task and agent are the rows of the navigation.
export const task = (page, info, id) => phone(info) ? side(page).getByRole("button", { name: new RegExp("^" + id.replaceAll(".", "\\.") + ", ") }) : side(page).getByRole("treeitem", { name: new RegExp("^" + id.replaceAll(".", "\\.") + ", ") });
export const agent = (page, info, id, seat) => phone(info) ? side(page).getByRole("button", { name: id + "/" + seat + ", " }) : side(page).getByRole("treeitem", { name: seat + " of " + id + ", " });

// openTask opens task id from the navigation, as a person goes back to it from one of its tabs.
export async function openTask(page, info, id) {
  if (phone(info) && !(await page.locator("[data-screen=hub]").count())) await toTasks(page);
  await task(page, info, id).first().click();
}
