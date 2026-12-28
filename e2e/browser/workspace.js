// How a spec finds its way in the workspace: the tab on screen, a page and an agent, each reached as
// a person does on a phone and on a desktop.
export const tab = (page) => page.locator(".tab-body:not([hidden])");

const phone = (info) => info.project.name === "phone";
const side = (page) => page.getByRole("navigation", { name: "Workbench" });

// openPage opens one of the workspace's pages from the Other menu: at the tree's foot on a desktop, in
// the bottom bar on a phone. An entry's name can end with a count.
export async function openPage(page, info, name) {
  if (phone(info)) await toTasks(page);
  const nav = phone(info) ? page.getByRole("navigation", { name: "Sections" }) : side(page);
  await nav.getByRole("button", { name: "Other", exact: true }).click();
  await page.getByRole("menu", { name: "Other" }).getByRole("menuitem", { name: new RegExp("^" + name + "( ?\\d+)?$") }).click();
}

// newTask opens the New task dialog: from the tree on a desktop, from the Other menu on a phone.
export async function newTask(page, info) {
  if (phone(info)) await openPage(page, info, "New task");
  else await side(page).getByRole("button", { name: "New task", exact: true }).first().click();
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
