/**
 * Constants the platform console uses.
 *
 * The customer app's barrel also re-exports chat, content-type and tool
 * constants. None of that has a home here — this console has no chat surface —
 * so the barrel is narrowed rather than copied wholesale.
 */
export { LOCAL_STORAGE_KEY } from "./storage";
export { URL_PARAM_VALUE, ROUTE } from "./ui";
