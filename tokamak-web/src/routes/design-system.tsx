import { createFileRoute, notFound } from "@tanstack/react-router";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
  Alert,
  AlertDescription,
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
  AlertTitle,
  Avatar,
  AvatarFallback,
  AvatarImage,
  Badge,
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
  Button,
  ButtonGroup,
  ButtonGroupSeparator,
  ButtonGroupText,
  Card,
  CardContent,
  CardDescription,
  CardFooter,
  CardHeader,
  CardTitle,
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
  Command,
  CommandEmpty,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
  CommandSeparator,
  CommandShortcut,
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
  Drawer,
  DrawerClose,
  DrawerContent,
  DrawerDescription,
  DrawerFooter,
  DrawerHeader,
  DrawerTitle,
  DrawerTrigger,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
  Field,
  FieldDescription,
  FieldError,
  FieldLabel,
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
  Input,
  InputGroup,
  InputGroupAddon,
  InputGroupButton,
  InputGroupInput,
  InputGroupText,
  Label,
  Pagination,
  PaginationContent,
  PaginationEllipsis,
  PaginationItem,
  PaginationLink,
  PaginationNext,
  PaginationPrevious,
  Popover,
  PopoverContent,
  PopoverTrigger,
  Progress,
  RadioGroup,
  RadioGroupItem,
  ScrollArea,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Separator,
  Sheet,
  SheetClose,
  SheetContent,
  SheetDescription,
  SheetFooter,
  SheetHeader,
  SheetTitle,
  SheetTrigger,
  Skeleton,
  Switch,
  Table,
  TableBody,
  TableCaption,
  TableCell,
  TableFooter,
  TableHead,
  TableHeader,
  TableRow,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  Textarea,
  Toaster,
  Toggle,
  ToggleGroup,
  ToggleGroupItem,
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
  toast,
} from "@tokamak/ui";
import {
  AlertCircle,
  AlignCenter,
  AlignLeft,
  AlignRight,
  AtSign,
  Bell,
  Bold,
  Calculator,
  Calendar,
  Check,
  ChevronDown,
  Inbox,
  Italic,
  LogOut,
  Mail,
  Plus,
  Search,
  Settings,
  Smile,
  Terminal,
  Trash2,
  AlertTriangle,
  Underline,
  User,
} from "lucide-react";

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <div className="mb-12">
      <h2 className="text-lg font-semibold text-foreground mb-1">{title}</h2>
      <Separator className="mb-6" />
      {children}
    </div>
  );
}

function TokenSwatch({ name, variable }: { name: string; variable: string }) {
  return (
    <div className="flex flex-col gap-1.5 w-20">
      <div
        className="h-12 w-full rounded-md border shadow-xs"
        style={{ background: `var(${variable})` }}
      />
      <p className="text-xs font-medium text-foreground truncate">{name}</p>
      <p className="text-xs text-muted-foreground truncate">{variable}</p>
    </div>
  );
}

function DesignSystemPage() {
  return (
    <div className="min-h-screen bg-background text-foreground">
      <div className="max-w-5xl mx-auto px-8 py-12">
        {/* Header */}
        <div className="mb-16">
          <h1 className="text-4xl font-bold text-foreground mb-2">Tokamak Design System</h1>
          <p className="text-muted-foreground text-lg">Component library & visual language</p>
        </div>

        {/* Colors */}
        <Section title="Colors">
          <div className="space-y-6">
            <div>
              <p className="text-sm text-muted-foreground mb-3">Brand & Semantic</p>
              <div className="flex flex-wrap gap-4">
                <TokenSwatch name="Primary" variable="--primary" />
                <TokenSwatch name="Secondary" variable="--secondary" />
                <TokenSwatch name="Accent" variable="--accent" />
                <TokenSwatch name="Destructive" variable="--destructive" />
                <TokenSwatch name="Muted" variable="--muted" />
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">Surface</p>
              <div className="flex flex-wrap gap-4">
                <TokenSwatch name="Background" variable="--background" />
                <TokenSwatch name="Card" variable="--card" />
                <TokenSwatch name="Popover" variable="--popover" />
                <TokenSwatch name="Sidebar" variable="--sidebar" />
                <TokenSwatch name="Border" variable="--border" />
                <TokenSwatch name="Input" variable="--input" />
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">Charts</p>
              <div className="flex flex-wrap gap-4">
                <TokenSwatch name="Chart 1" variable="--chart-1" />
                <TokenSwatch name="Chart 2" variable="--chart-2" />
                <TokenSwatch name="Chart 3" variable="--chart-3" />
                <TokenSwatch name="Chart 4" variable="--chart-4" />
                <TokenSwatch name="Chart 5" variable="--chart-5" />
              </div>
            </div>
          </div>
        </Section>

        {/* Typography */}
        <Section title="Typography">
          <div className="space-y-4">
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">4xl / RiBold</span>
              <p className="text-4xl font-bold">The quick brown fox</p>
            </div>
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">3xl / RiBold</span>
              <p className="text-3xl font-bold">The quick brown fox</p>
            </div>
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">2xl / Semi</span>
              <p className="text-2xl font-semibold">The quick brown fox</p>
            </div>
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">xl / Semi</span>
              <p className="text-xl font-semibold">The quick brown fox</p>
            </div>
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">lg / Medium</span>
              <p className="text-lg font-medium">The quick brown fox</p>
            </div>
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">base / Normal</span>
              <p className="text-base">The quick brown fox jumps over the lazy dog</p>
            </div>
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">sm / Normal</span>
              <p className="text-sm text-muted-foreground">The quick brown fox jumps over the lazy dog</p>
            </div>
            <div className="flex items-baseline gap-4">
              <span className="text-xs text-muted-foreground w-20">xs / Normal</span>
              <p className="text-xs text-muted-foreground">The quick brown fox jumps over the lazy dog</p>
            </div>
          </div>
        </Section>

        {/* Buttons */}
        <Section title="Button">
          <div className="space-y-6">
            <div>
              <p className="text-sm text-muted-foreground mb-3">Variants</p>
              <div className="flex flex-wrap items-center gap-3">
                <Button variant="default">Default</Button>
                <Button variant="secondary">Secondary</Button>
                <Button variant="outline">Outline</Button>
                <Button variant="ghost">Ghost</Button>
                <Button variant="link">Link</Button>
                <Button variant="destructive">Destructive</Button>
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">Sizes</p>
              <div className="flex flex-wrap items-center gap-3">
                <Button size="lg">Large</Button>
                <Button size="default">Default</Button>
                <Button size="sm">Small</Button>
                <Button size="icon"><Plus /></Button>
                <Button size="icon-sm"><Plus /></Button>
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">With Icons</p>
              <div className="flex flex-wrap items-center gap-3">
                <Button><Plus /> New Chat</Button>
                <Button variant="outline"><Search /> Search</Button>
                <Button variant="secondary"><Settings /> Settings</Button>
                <Button variant="destructive"><Trash2 /> Delete</Button>
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">States</p>
              <div className="flex flex-wrap items-center gap-3">
                <Button disabled>Disabled</Button>
                <Button variant="outline" disabled>Disabled Outline</Button>
              </div>
            </div>
          </div>
        </Section>

        {/* Badge */}
        <Section title="Badge">
          <div className="flex flex-wrap items-center gap-3">
            <Badge variant="default">Default</Badge>
            <Badge variant="secondary">Secondary</Badge>
            <Badge variant="outline">Outline</Badge>
            <Badge variant="destructive">Destructive</Badge>
            <Badge variant="default"><Check className="size-3" /> Completed</Badge>
            <Badge variant="secondary"><Bell className="size-3" /> 12</Badge>
            <Badge variant="destructive"><AlertTriangle className="size-3" /> Error</Badge>
          </div>
        </Section>

        {/* Form Controls */}
        <Section title="Form Controls">
          <div className="grid grid-cols-2 gap-8">
            <div className="space-y-4">
              <div className="space-y-1.5">
                <Label htmlFor="text-input">Text Input</Label>
                <Input id="text-input" placeholder="Enter your message..." />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="search-input">Search Input</Label>
                <div className="relative">
                  <Search className="absolute left-3 top-1/2 -translate-y-1/2 size-4 text-muted-foreground" />
                  <Input id="search-input" className="pl-9" placeholder="Search..." />
                </div>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="disabled-input">Disabled Input</Label>
                <Input id="disabled-input" disabled placeholder="Disabled field" />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="select-demo">Select</Label>
                <Select>
                  <SelectTrigger id="select-demo">
                    <SelectValue placeholder="Select a model" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="gpt4">GPT-4o</SelectItem>
                    <SelectItem value="claude">Claude 3.5 Sonnet</SelectItem>
                    <SelectItem value="gemini">Gemini 1.5 Pro</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            </div>
            <div className="space-y-4">
              <div className="space-y-1.5">
                <Label htmlFor="textarea-demo">Textarea</Label>
                <Textarea id="textarea-demo" placeholder="Write your prompt here..." rows={4} />
              </div>
              <div className="space-y-3">
                <Label>Toggle</Label>
                <div className="space-y-2">
                  <div className="flex items-center gap-3">
                    <Switch id="s1" defaultChecked />
                    <Label htmlFor="s1">Enabled</Label>
                  </div>
                  <div className="flex items-center gap-3">
                    <Switch id="s2" />
                    <Label htmlFor="s2">Disabled</Label>
                  </div>
                  <div className="flex items-center gap-3">
                    <Switch id="s3" disabled />
                    <Label htmlFor="s3" className="text-muted-foreground">Locked</Label>
                  </div>
                </div>
              </div>
            </div>
          </div>
        </Section>

        {/* Avatar */}
        <Section title="Avatar">
          <div className="flex flex-wrap items-end gap-6">
            <div className="flex flex-col items-center gap-2">
              <Avatar className="size-16">
                <AvatarImage src="https://github.com/shadcn.png" />
                <AvatarFallback>SC</AvatarFallback>
              </Avatar>
              <span className="text-xs text-muted-foreground">xl (64px)</span>
            </div>
            <div className="flex flex-col items-center gap-2">
              <Avatar className="size-10">
                <AvatarImage src="https://github.com/shadcn.png" />
                <AvatarFallback>SC</AvatarFallback>
              </Avatar>
              <span className="text-xs text-muted-foreground">md (40px)</span>
            </div>
            <div className="flex flex-col items-center gap-2">
              <Avatar className="size-8">
                <AvatarFallback>JD</AvatarFallback>
              </Avatar>
              <span className="text-xs text-muted-foreground">sm (32px)</span>
            </div>
            <div className="flex flex-col items-center gap-2">
              <Avatar className="size-6">
                <AvatarFallback className="text-[10px]">AI</AvatarFallback>
              </Avatar>
              <span className="text-xs text-muted-foreground">xs (24px)</span>
            </div>
            <div className="flex -space-x-2 ml-4">
              {["A", "B", "C", "D"].map((l) => (
                <Avatar key={l} className="size-8 border-2 border-background">
                  <AvatarFallback className="text-xs">{l}</AvatarFallback>
                </Avatar>
              ))}
            </div>
          </div>
        </Section>

        {/* Progress & Skeleton */}
        <Section title="Feedback">
          <div className="space-y-6">
            <div>
              <p className="text-sm text-muted-foreground mb-3">Progress</p>
              <div className="space-y-3 max-w-sm">
                <Progress value={25} />
                <Progress value={50} />
                <Progress value={75} />
                <Progress value={100} />
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">Skeleton</p>
              <div className="space-y-3 max-w-sm">
                <Skeleton className="h-4 w-full" />
                <Skeleton className="h-4 w-4/5" />
                <Skeleton className="h-4 w-3/5" />
                <div className="flex items-center gap-3 pt-2">
                  <Skeleton className="size-10 rounded-full" />
                  <div className="space-y-2 flex-1">
                    <Skeleton className="h-4 w-full" />
                    <Skeleton className="h-3 w-4/5" />
                  </div>
                </div>
              </div>
            </div>
          </div>
        </Section>

        {/* Card */}
        <Section title="Card">
          <div className="grid grid-cols-3 gap-4">
            <Card>
              <CardHeader>
                <CardTitle>API Usage</CardTitle>
                <CardDescription>Your usage this month</CardDescription>
              </CardHeader>
              <CardContent>
                <p className="text-3xl font-bold">12,450</p>
                <p className="text-sm text-muted-foreground mt-1">tokens used</p>
                <Progress value={62} className="mt-3" />
              </CardContent>
              <CardFooter>
                <Button variant="outline" size="sm" className="w-full">View Details</Button>
              </CardFooter>
            </Card>
            <Card>
              <CardHeader>
                <CardTitle>Active Models</CardTitle>
                <CardDescription>Connected providers</CardDescription>
              </CardHeader>
              <CardContent className="space-y-3">
                {["GPT-4o", "Claude 3.5", "Gemini Pro"].map((m) => (
                  <div key={m} className="flex items-center justify-between">
                    <span className="text-sm">{m}</span>
                    <Badge variant="secondary"><Check className="size-3" /> Active</Badge>
                  </div>
                ))}
              </CardContent>
            </Card>
            <Card>
              <CardHeader>
                <CardTitle>Quick Actions</CardTitle>
              </CardHeader>
              <CardContent className="space-y-2">
                <Button variant="outline" size="sm" className="w-full justify-start gap-2">
                  <Plus className="size-4" /> New Conversation
                </Button>
                <Button variant="outline" size="sm" className="w-full justify-start gap-2">
                  <Search className="size-4" /> Search History
                </Button>
                <Button variant="outline" size="sm" className="w-full justify-start gap-2">
                  <Settings className="size-4" /> Settings
                </Button>
              </CardContent>
            </Card>
          </div>
        </Section>

        {/* Dropdown & Collapsible */}
        <Section title="Overlay & Disclosure">
          <div className="flex flex-wrap items-start gap-8">
            <div>
              <p className="text-sm text-muted-foreground mb-3">Dropdown RiMenuLine</p>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="outline">
                    Options <ChevronDown className="size-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent className="w-48">
                  <DropdownMenuLabel>My Account</DropdownMenuLabel>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem><User className="size-4" /> Profile</DropdownMenuItem>
                  <DropdownMenuItem><Settings className="size-4" /> Settings</DropdownMenuItem>
                  <DropdownMenuItem><Bell className="size-4" /> Notifications</DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem className="text-destructive"><LogOut className="size-4" /> Sign Out</DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">Alert Dialog</p>
              <AlertDialog>
                <AlertDialogTrigger asChild>
                  <Button variant="destructive"><Trash2 /> Delete Item</Button>
                </AlertDialogTrigger>
                <AlertDialogContent>
                  <AlertDialogHeader>
                    <AlertDialogTitle>Are you sure?</AlertDialogTitle>
                    <AlertDialogDescription>
                      This action cannot be undone. This will permanently delete your data.
                    </AlertDialogDescription>
                  </AlertDialogHeader>
                  <AlertDialogFooter>
                    <AlertDialogCancel>Cancel</AlertDialogCancel>
                    <AlertDialogAction>Delete</AlertDialogAction>
                  </AlertDialogFooter>
                </AlertDialogContent>
              </AlertDialog>
            </div>
            <div className="w-72">
              <p className="text-sm text-muted-foreground mb-3">Collapsible</p>
              <Collapsible>
                <CollapsibleTrigger asChild>
                  <Button variant="outline" className="w-full justify-between">
                    Advanced Settings <ChevronDown className="size-4" />
                  </Button>
                </CollapsibleTrigger>
                <CollapsibleContent className="mt-2 space-y-2 rounded-md border p-3">
                  <div className="flex items-center justify-between">
                    <Label className="text-sm">Debug mode</Label>
                    <Switch />
                  </div>
                  <div className="flex items-center justify-between">
                    <Label className="text-sm">Streaming</Label>
                    <Switch defaultChecked />
                  </div>
                  <div className="flex items-center justify-between">
                    <Label className="text-sm">Tool calls</Label>
                    <Switch defaultChecked />
                  </div>
                </CollapsibleContent>
              </Collapsible>
            </div>
          </div>
        </Section>

        {/* Separator */}
        <Section title="Separator">
          <div className="space-y-4">
            <div className="space-y-2">
              <p className="text-sm">Section above</p>
              <Separator />
              <p className="text-sm text-muted-foreground">Section below</p>
            </div>
            <div className="flex items-center gap-4 h-8">
              <span className="text-sm">Left</span>
              <Separator orientation="vertical" />
              <span className="text-sm">Middle</span>
              <Separator orientation="vertical" />
              <span className="text-sm">Right</span>
            </div>
          </div>
        </Section>

        {/* Dialog */}
        <Section title="Dialog">
          <div className="flex flex-wrap gap-3">
            <Dialog>
              <DialogTrigger asChild>
                <Button variant="outline">Open dialog</Button>
              </DialogTrigger>
              <DialogContent>
                <DialogHeader>
                  <DialogTitle>Create a new project</DialogTitle>
                  <DialogDescription>
                    Pick a name. You can change it later in settings.
                  </DialogDescription>
                </DialogHeader>
                <div className="grid gap-1.5">
                  <Label htmlFor="proj">Name</Label>
                  <Input id="proj" placeholder="my-project" />
                </div>
                <DialogFooter>
                  <DialogClose asChild>
                    <Button variant="outline">Cancel</Button>
                  </DialogClose>
                  <Button>Create</Button>
                </DialogFooter>
              </DialogContent>
            </Dialog>
          </div>
        </Section>

        {/* Sheet & Drawer */}
        <Section title="Side panels">
          <div className="flex flex-wrap gap-3">
            <Sheet>
              <SheetTrigger asChild>
                <Button variant="outline">Open Sheet (right)</Button>
              </SheetTrigger>
              <SheetContent>
                <SheetHeader>
                  <SheetTitle>Edit profile</SheetTitle>
                  <SheetDescription>Update your profile details.</SheetDescription>
                </SheetHeader>
                <div className="grid gap-3 px-4">
                  <div className="grid gap-1.5">
                    <Label htmlFor="sheet-name">Name</Label>
                    <Input id="sheet-name" defaultValue="Ashley" />
                  </div>
                </div>
                <SheetFooter>
                  <SheetClose asChild>
                    <Button>Save</Button>
                  </SheetClose>
                </SheetFooter>
              </SheetContent>
            </Sheet>
            <Drawer>
              <DrawerTrigger asChild>
                <Button variant="outline">Open Drawer (bottom)</Button>
              </DrawerTrigger>
              <DrawerContent>
                <DrawerHeader>
                  <DrawerTitle>Confirm action</DrawerTitle>
                  <DrawerDescription>This will sign you out everywhere.</DrawerDescription>
                </DrawerHeader>
                <DrawerFooter>
                  <Button variant="destructive">Sign out everywhere</Button>
                  <DrawerClose asChild>
                    <Button variant="outline">Cancel</Button>
                  </DrawerClose>
                </DrawerFooter>
              </DrawerContent>
            </Drawer>
          </div>
        </Section>

        {/* Tabs */}
        <Section title="Tabs">
          <Tabs defaultValue="overview" className="max-w-md">
            <TabsList>
              <TabsTrigger value="overview">Overview</TabsTrigger>
              <TabsTrigger value="usage">Usage</TabsTrigger>
              <TabsTrigger value="settings">Settings</TabsTrigger>
            </TabsList>
            <TabsContent value="overview" className="text-sm text-muted-foreground pt-4">
              High-level summary of your workspace.
            </TabsContent>
            <TabsContent value="usage" className="text-sm text-muted-foreground pt-4">
              Token + request counts for the current billing period.
            </TabsContent>
            <TabsContent value="settings" className="text-sm text-muted-foreground pt-4">
              Workspace settings and access controls.
            </TabsContent>
          </Tabs>
        </Section>

        {/* Popover / HoverCard / Tooltip */}
        <Section title="Hover & focus surfaces">
          <TooltipProvider>
            <div className="flex flex-wrap gap-6">
              <div>
                <p className="text-sm text-muted-foreground mb-3">Popover</p>
                <Popover>
                  <PopoverTrigger asChild>
                    <Button variant="outline">Dimensions</Button>
                  </PopoverTrigger>
                  <PopoverContent className="w-64 space-y-2">
                    <div className="text-sm font-medium">Set dimensions</div>
                    <p className="text-muted-foreground text-xs">Width × height for the layer.</p>
                  </PopoverContent>
                </Popover>
              </div>
              <div>
                <p className="text-sm text-muted-foreground mb-3">HoverCard</p>
                <HoverCard>
                  <HoverCardTrigger className="underline-offset-4 hover:underline" asChild>
                    <a href="#" className="text-sm">@example-org</a>
                  </HoverCardTrigger>
                  <HoverCardContent className="w-72 text-sm">
                    <div className="font-semibold mb-1">Example Org</div>
                    <p className="text-muted-foreground text-xs">
                      Orchestration for human + agent + robot work.
                    </p>
                  </HoverCardContent>
                </HoverCard>
              </div>
              <div>
                <p className="text-sm text-muted-foreground mb-3">Tooltip</p>
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button variant="outline"><AlertCircle /> Hover me</Button>
                  </TooltipTrigger>
                  <TooltipContent>Inline help text</TooltipContent>
                </Tooltip>
              </div>
            </div>
          </TooltipProvider>
        </Section>

        {/* Command palette */}
        <Section title="Command palette">
          <Command className="w-80 rounded-lg border shadow-md">
            <CommandInput placeholder="Type a command…" />
            <CommandList>
              <CommandEmpty>No results found.</CommandEmpty>
              <CommandGroup heading="Suggestions">
                <CommandItem><Calendar /> Calendar</CommandItem>
                <CommandItem><Smile /> Search Emoji</CommandItem>
                <CommandItem><Calculator /> Calculator</CommandItem>
              </CommandGroup>
              <CommandSeparator />
              <CommandGroup heading="Settings">
                <CommandItem>
                  <User /> Profile
                  <CommandShortcut>⌘P</CommandShortcut>
                </CommandItem>
                <CommandItem>
                  <Settings /> Settings
                  <CommandShortcut>⌘S</CommandShortcut>
                </CommandItem>
              </CommandGroup>
            </CommandList>
          </Command>
        </Section>

        {/* Composition primitives */}
        <Section title="Composition">
          <div className="space-y-6">
            <div>
              <p className="text-sm text-muted-foreground mb-3">ButtonGroup</p>
              <div className="flex flex-wrap gap-4">
                <ButtonGroup>
                  <Button variant="outline">Day</Button>
                  <Button variant="outline">Week</Button>
                  <Button variant="outline">Month</Button>
                </ButtonGroup>
                <ButtonGroup>
                  <Button variant="outline">Previous</Button>
                  <ButtonGroupText>Page 3 of 12</ButtonGroupText>
                  <Button variant="outline">Next</Button>
                </ButtonGroup>
                <ButtonGroup>
                  <Button variant="outline">Save</Button>
                  <ButtonGroupSeparator />
                  <Button variant="outline">Save as draft</Button>
                </ButtonGroup>
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">InputGroup</p>
              <div className="grid grid-cols-2 gap-4 max-w-2xl">
                <InputGroup>
                  <InputGroupAddon>
                    <Search />
                  </InputGroupAddon>
                  <InputGroupInput placeholder="Search docs…" />
                </InputGroup>
                <InputGroup>
                  <InputGroupAddon>
                    <AtSign />
                    <InputGroupText>github.com/</InputGroupText>
                  </InputGroupAddon>
                  <InputGroupInput placeholder="username" />
                </InputGroup>
                <InputGroup>
                  <InputGroupInput placeholder="Referral code" />
                  <InputGroupAddon align="inline-end">
                    <InputGroupButton>Apply</InputGroupButton>
                  </InputGroupAddon>
                </InputGroup>
                <InputGroup>
                  <InputGroupAddon>
                    <Mail />
                  </InputGroupAddon>
                  <InputGroupInput type="email" placeholder="you@corp.test" />
                </InputGroup>
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">Field</p>
              <div className="grid grid-cols-2 gap-4 max-w-2xl">
                <Field>
                  <FieldLabel htmlFor="ds-email">Email</FieldLabel>
                  <Input id="ds-email" type="email" placeholder="you@corp.test" />
                  <FieldDescription>We'll never share your email.</FieldDescription>
                </Field>
                <Field>
                  <FieldLabel htmlFor="ds-email-bad">Email (invalid)</FieldLabel>
                  <Input id="ds-email-bad" aria-invalid defaultValue="not-an-email" />
                  <FieldError>Enter a valid email address.</FieldError>
                </Field>
              </div>
            </div>
          </div>
        </Section>

        {/* Empty state */}
        <Section title="Empty state">
          <Empty className="border-border w-96 rounded-lg border border-dashed">
            <EmptyHeader>
              <EmptyMedia variant="icon">
                <Inbox />
              </EmptyMedia>
              <EmptyTitle>No notifications</EmptyTitle>
              <EmptyDescription>
                When something needs your attention, it'll show up here.
              </EmptyDescription>
            </EmptyHeader>
            <EmptyContent>
              <Button variant="outline" size="sm">Refresh</Button>
            </EmptyContent>
          </Empty>
        </Section>

        {/* Sonner (toast) */}
        <Section title="Toast (Sonner)">
          <Toaster />
          <div className="flex flex-wrap gap-2">
            <Button onClick={() => toast("Saved")}>Default</Button>
            <Button variant="outline" onClick={() => toast.success("All set!")}>
              Success
            </Button>
            <Button variant="outline" onClick={() => toast.info("Heads up.")}>
              Info
            </Button>
            <Button variant="outline" onClick={() => toast.warning("Careful.")}>
              Warning
            </Button>
            <Button variant="destructive" onClick={() => toast.error("Something broke")}>
              Error
            </Button>
          </div>
        </Section>

        {/* animated-ring (replaces removed BorderAnimate) */}
        <Section title="Animated ring">
          <div className="flex flex-wrap gap-4">
            <div className="bg-card relative h-24 w-72 rounded-xl p-4">
              <div
                aria-hidden
                className="animated-ring absolute inset-0 rounded-[inherit]"
              />
              <div className="text-sm font-medium">Active session</div>
              <div className="text-muted-foreground text-xs">
                Conic-gradient sweep traces the border.
              </div>
            </div>
          </div>
        </Section>

        {/* Alert */}
        <Section title="Alert">
          <div className="space-y-3 max-w-lg">
            <Alert>
              <Terminal />
              <AlertTitle>Heads up!</AlertTitle>
              <AlertDescription>
                You can install new components from the CLI.
              </AlertDescription>
            </Alert>
            <Alert variant="destructive">
              <AlertCircle />
              <AlertTitle>Build failed</AlertTitle>
              <AlertDescription>
                Check the build output for TypeScript errors.
              </AlertDescription>
            </Alert>
          </div>
        </Section>

        {/* Accordion */}
        <Section title="Accordion">
          <Accordion type="single" collapsible className="max-w-md">
            <AccordionItem value="brand">
              <AccordionTrigger>What is the brand?</AccordionTrigger>
              <AccordionContent>
                Blaze Orange on warm cream surfaces; dark mode is warm olive with
                bumped orange for legibility.
              </AccordionContent>
            </AccordionItem>
            <AccordionItem value="stack">
              <AccordionTrigger>What stack does the DS use?</AccordionTrigger>
              <AccordionContent>
                Radix UI + CVA + Tailwind v4 + Storybook 9.
              </AccordionContent>
            </AccordionItem>
            <AccordionItem value="consumers">
              <AccordionTrigger>Who consumes @tokamak/ui?</AccordionTrigger>
              <AccordionContent>
                tokamak-web today; docs and platform consume tokens.css.
              </AccordionContent>
            </AccordionItem>
          </Accordion>
        </Section>

        {/* Breadcrumb */}
        <Section title="Breadcrumb">
          <Breadcrumb>
            <BreadcrumbList>
              <BreadcrumbItem>
                <BreadcrumbLink href="/">Home</BreadcrumbLink>
              </BreadcrumbItem>
              <BreadcrumbSeparator />
              <BreadcrumbItem>
                <BreadcrumbLink href="/docs">Docs</BreadcrumbLink>
              </BreadcrumbItem>
              <BreadcrumbSeparator />
              <BreadcrumbItem>
                <BreadcrumbPage>Design system</BreadcrumbPage>
              </BreadcrumbItem>
            </BreadcrumbList>
          </Breadcrumb>
        </Section>

        {/* Pagination */}
        <Section title="Pagination">
          <Pagination>
            <PaginationContent>
              <PaginationItem>
                <PaginationPrevious href="#" />
              </PaginationItem>
              <PaginationItem>
                <PaginationLink href="#">1</PaginationLink>
              </PaginationItem>
              <PaginationItem>
                <PaginationLink href="#" isActive>2</PaginationLink>
              </PaginationItem>
              <PaginationItem>
                <PaginationLink href="#">3</PaginationLink>
              </PaginationItem>
              <PaginationItem>
                <PaginationEllipsis />
              </PaginationItem>
              <PaginationItem>
                <PaginationNext href="#" />
              </PaginationItem>
            </PaginationContent>
          </Pagination>
        </Section>

        {/* Radio group */}
        <Section title="Radio group">
          <RadioGroup defaultValue="opus-4-7" className="max-w-md">
            <div className="flex items-center gap-2">
              <RadioGroupItem value="opus-4-7" id="dsm-r1" />
              <Label htmlFor="dsm-r1">Claude Opus 4.7</Label>
            </div>
            <div className="flex items-center gap-2">
              <RadioGroupItem value="sonnet-4-6" id="dsm-r2" />
              <Label htmlFor="dsm-r2">Claude Sonnet 4.6</Label>
            </div>
            <div className="flex items-center gap-2">
              <RadioGroupItem value="haiku-4-5" id="dsm-r3" />
              <Label htmlFor="dsm-r3">Claude Haiku 4.5</Label>
            </div>
          </RadioGroup>
        </Section>

        {/* Scroll area */}
        <Section title="Scroll area">
          <ScrollArea className="h-48 w-72 rounded-md border p-4">
            <h4 className="mb-3 text-sm font-medium">Tags</h4>
            <div className="space-y-1">
              {Array.from({ length: 40 }).map((_, i) => (
                <div key={i} className="text-xs">tag-{(i + 1).toString().padStart(2, "0")}</div>
              ))}
            </div>
          </ScrollArea>
        </Section>

        {/* Table */}
        <Section title="Table">
          <div className="max-w-2xl">
            <Table>
              <TableCaption>Recent invoices.</TableCaption>
              <TableHeader>
                <TableRow>
                  <TableHead className="w-24">Invoice</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>Method</TableHead>
                  <TableHead className="text-right">Amount</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                <TableRow>
                  <TableCell className="font-medium">INV001</TableCell>
                  <TableCell>Paid</TableCell>
                  <TableCell>Credit Card</TableCell>
                  <TableCell className="text-right">$250.00</TableCell>
                </TableRow>
                <TableRow>
                  <TableCell className="font-medium">INV002</TableCell>
                  <TableCell>Pending</TableCell>
                  <TableCell>PayPal</TableCell>
                  <TableCell className="text-right">$150.00</TableCell>
                </TableRow>
                <TableRow>
                  <TableCell className="font-medium">INV003</TableCell>
                  <TableCell>Unpaid</TableCell>
                  <TableCell>Bank Transfer</TableCell>
                  <TableCell className="text-right">$350.00</TableCell>
                </TableRow>
              </TableBody>
              <TableFooter>
                <TableRow>
                  <TableCell colSpan={3}>Total</TableCell>
                  <TableCell className="text-right">$750.00</TableCell>
                </TableRow>
              </TableFooter>
            </Table>
          </div>
        </Section>

        {/* Toggle + ToggleGroup */}
        <Section title="Toggle">
          <div className="space-y-6">
            <div>
              <p className="text-sm text-muted-foreground mb-3">Single Toggle</p>
              <div className="flex flex-wrap items-center gap-2">
                <Toggle aria-label="Toggle bold"><Bold /></Toggle>
                <Toggle variant="outline" aria-label="Toggle italic"><Italic /></Toggle>
                <Toggle aria-label="Toggle underline"><Underline /> Underline</Toggle>
              </div>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">ToggleGroup (single)</p>
              <ToggleGroup type="single" defaultValue="left" variant="outline">
                <ToggleGroupItem value="left" aria-label="Align left"><AlignLeft /></ToggleGroupItem>
                <ToggleGroupItem value="center" aria-label="Align center"><AlignCenter /></ToggleGroupItem>
                <ToggleGroupItem value="right" aria-label="Align right"><AlignRight /></ToggleGroupItem>
              </ToggleGroup>
            </div>
            <div>
              <p className="text-sm text-muted-foreground mb-3">ToggleGroup (multiple)</p>
              <ToggleGroup type="multiple" variant="outline">
                <ToggleGroupItem value="bold" aria-label="Bold"><Bold /></ToggleGroupItem>
                <ToggleGroupItem value="italic" aria-label="Italic"><Italic /></ToggleGroupItem>
                <ToggleGroupItem value="underline" aria-label="Underline"><Underline /></ToggleGroupItem>
              </ToggleGroup>
            </div>
          </div>
        </Section>

        {/* Spacing & Radius */}
        <Section title="Spacing & Radius">
          <div className="flex flex-wrap gap-4 items-end">
            {[
              { label: "sm", cls: "rounded-sm" },
              { label: "md", cls: "rounded-md" },
              { label: "lg", cls: "rounded-lg" },
              { label: "xl", cls: "rounded-xl" },
              { label: "full", cls: "rounded-full" },
            ].map(({ label, cls }) => (
              <div key={label} className="flex flex-col items-center gap-2">
                <div className={`size-12 bg-primary ${cls}`} />
                <span className="text-xs text-muted-foreground">{label}</span>
              </div>
            ))}
          </div>
        </Section>
      </div>
    </div>
  );
}

export const Route = createFileRoute("/design-system")({
  // A component playground for development builds only. It is not a product
  // page, and its sample alerts ("Build failed", "Heads up!") read like real
  // state to a signed-in user who reaches the address in production.
  beforeLoad: () => {
    if (!import.meta.env.DEV) throw notFound();
  },
  component: DesignSystemPage,
});
