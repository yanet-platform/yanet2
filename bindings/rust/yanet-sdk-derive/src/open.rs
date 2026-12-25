//! Call views, with or without the placement-free record of a component.

use proc_macro2::{Span, TokenStream};
use quote::{ToTokens, format_ident, quote, quote_spanned};
use syn::{
    Data, DeriveInput, Fields, GenericArgument, GenericParam, Generics, Ident, Lifetime, PathArguments, Token,
    TraitBoundModifier, Type, TypeParamBound, WherePredicate,
    parse::Parse,
    spanned::Spanned,
    visit::{self, Visit},
    visit_mut::VisitMut,
};

/// Renames one lifetime in what it visits.
struct Rename<'a> {
    from: &'a Lifetime,
    to: &'a Lifetime,
}

impl VisitMut for Rename<'_> {
    fn visit_lifetime_mut(&mut self, lifetime: &mut Lifetime) {
        if lifetime.ident == self.from.ident {
            *lifetime = self.to.clone();
        }
    }
}

struct Names<'a> {
    lifetime: &'a Lifetime,
    found: bool,
    self_type: Option<Span>,
}

impl<'ast> Visit<'ast> for Names<'_> {
    fn visit_ident(&mut self, ident: &'ast Ident) {
        if ident == "Self" {
            self.self_type = Some(ident.span());
        }
    }

    fn visit_lifetime(&mut self, lifetime: &'ast Lifetime) {
        self.found |= lifetime.ident == self.lifetime.ident;
        visit::visit_lifetime(self, lifetime);
    }
}

/// Names whose meaning depends on the enclosing view.
fn names<'a>(ty: &Type, lifetime: &'a Lifetime) -> Names<'a> {
    let mut names = Names {
        lifetime,
        found: false,
        self_type: None,
    };
    names.visit_type(ty);
    names
}

/// Whether a type is a path whose last segment has the name.
fn named(ty: &Type, name: &str) -> bool {
    match ty {
        Type::Path(path) if path.qself.is_none() => path.path.segments.last().is_some_and(|last| last.ident == name),
        _ => false,
    }
}

/// Whether a type is an `Option`, by the last segment of its path.
fn optional(ty: &Type) -> bool {
    named(ty, "Option")
}

/// The generic arguments of the last segment of a path type.
fn arguments(ty: &Type) -> impl Iterator<Item = &GenericArgument> {
    let arguments = match ty {
        Type::Path(path) => path.path.segments.last().map(|last| &last.arguments),
        _ => None,
    };
    arguments
        .into_iter()
        .filter_map(|arguments| match arguments {
            PathArguments::AngleBracketed(args) => Some(args.args.iter()),
            _ => None,
        })
        .flatten()
}

fn type_arguments(ty: &Type) -> impl Iterator<Item = &Type> {
    arguments(ty).filter_map(|arg| match arg {
        GenericArgument::Type(ty) => Some(ty),
        _ => None,
    })
}

/// Parentheses and invisible groups around macro arguments preserve the shape.
fn ungroup(ty: &Type) -> &Type {
    match ty {
        Type::Paren(paren) => ungroup(&paren.elem),
        Type::Group(group) => ungroup(&group.elem),
        _ => ty,
    }
}

/// Infers payload bounds only where the field syntax names worker memory.
///
/// The values of a slice take the given trait: a record stores a descriptor,
/// whose values the dataplane may map at a second address, and a view only
/// borrows them.
fn bound_payloads(ty: &Type, sdk: &Ident, values: &TokenStream, generics: &mut Generics) {
    let ty = ungroup(ty);
    match ty {
        Type::Reference(reference) if reference.mutability.is_some() => {
            let predicate = match ungroup(&reference.elem) {
                Type::Slice(slice) => {
                    let payload = &slice.elem;
                    syn::parse_quote!(#payload: ::core::marker::Copy + #values)
                }
                payload => syn::parse_quote!(#payload: ::core::marker::Copy + #sdk::ShmLayout),
            };
            generics.make_where_clause().predicates.push(predicate);
        }
        Type::Array(array) => bound_payloads(&array.elem, sdk, values, generics),
        Type::Tuple(tuple) => {
            for elem in &tuple.elems {
                bound_payloads(elem, sdk, values, generics);
            }
        }
        Type::Path(_) if optional(ty) => {
            for ty in type_arguments(ty) {
                bound_payloads(ty, sdk, values, generics);
            }
        }
        _ => {}
    }
}

/// A component's record supplies every field. A call-only view can also
/// combine inputs prepared separately.
pub enum Derive {
    Open,
    Storage,
}

/// Refuses what would put a bound on a component's record or make its
/// fields mean something else there: a bound on the declaration, other than
/// `?Sized`, and a bound on the loan.
///
/// Bounds belong on implementations, the generated ones included, through
/// `#[open(bound(..))]`. The record and the prepared twin keep none, so a
/// generic parent naming the record gets no implied bound.
fn check_component(generics: &Generics) -> syn::Result<()> {
    let refused = |spanned: &dyn ToTokens| {
        syn::Error::new_spanned(
            spanned,
            "Storage takes no bounds on the component's declaration but `?Sized`; put them on impls, and those of the derive in #[open(bound(..))]",
        )
    };
    let relaxed = |bound: &TypeParamBound| matches!(bound, TypeParamBound::Trait(bound) if matches!(bound.modifier, TraitBoundModifier::Maybe(..)));
    for predicate in generics.where_clause.iter().flat_map(|clause| &clause.predicates) {
        match predicate {
            WherePredicate::Type(bound) if bound.lifetimes.is_none() && bound.bounds.iter().all(relaxed) => {}
            predicate => return Err(refused(predicate)),
        }
    }
    for param in &generics.params {
        match param {
            GenericParam::Lifetime(lifetime) if !lifetime.bounds.is_empty() => return Err(refused(lifetime)),
            GenericParam::Type(ty) => {
                if let Some(bound) = ty.bounds.iter().find(|bound| !relaxed(bound)) {
                    return Err(refused(bound));
                }
            }
            _ => {}
        }
    }
    Ok(())
}

/// The record's type of a field that names the loan, spanned at the field,
/// so that a field the record cannot store fails there: what a mutable
/// borrow of the loan borrows, its value or a `VSlice` of its values, and
/// any other type's record, named through `Storage`. The loan becomes
/// `'static` in the record's types alone.
///
/// A shared borrow and a mutable borrow of a type that borrows too, such as
/// a component, store nothing and are refused.
fn record_field(ty: &Type, call: &Lifetime, sdk: &Ident) -> syn::Result<TokenStream> {
    let span = ty.span();
    // The crate's alias at the field, so that an error naming the type
    // points there rather than at the derive. Its hygiene stays the
    // derive's, so unused_qualifications does not flag the path when the
    // module imports VSlice too.
    let sdk = Ident::new(&sdk.to_string(), Span::mixed_site().located_at(span));
    let ty = ungroup(ty);
    if let Type::Reference(reference) = ty {
        let loan = reference
            .lifetime
            .as_ref()
            .is_some_and(|lifetime| lifetime.ident == call.ident);
        let payload = ungroup(&reference.elem);
        if reference.mutability.is_none() || !loan || names(payload, call).found {
            return Err(syn::Error::new_spanned(
                ty,
                "a component field borrows `&'a mut T` or `&'a mut [T]` for its loan, or is a component; a shared borrow, or a borrow of a component, stores nothing",
            ));
        }
        return Ok(match payload {
            Type::Slice(slice) => {
                let element = &slice.elem;
                quote_spanned!(span=> #sdk::VSlice<#element>)
            }
            payload => quote_spanned!(span=> #payload),
        });
    }
    let mut ty = ty.clone();
    Rename {
        from: call,
        to: &Lifetime::new("'static", span),
    }
    .visit_type_mut(&mut ty);
    Ok(quote_spanned!(span=> #sdk::RecordOf<#ty>))
}

/// A predicate of `#[open(bound(..))]` as the record's implementation states
/// it: for every loan when it names the loan, which that implementation has
/// not.
fn record_bound(predicate: &WherePredicate, call: &Lifetime, p: &Lifetime) -> syn::Result<WherePredicate> {
    let mut found = Names {
        lifetime: call,
        found: false,
        self_type: None,
    };
    found.visit_where_predicate(predicate);
    if !found.found {
        return Ok(predicate.clone());
    }
    let mut renamed = predicate.clone();
    Rename { from: call, to: p }.visit_where_predicate_mut(&mut renamed);
    match renamed {
        WherePredicate::Type(mut bound) if bound.lifetimes.is_none() => {
            bound.lifetimes = Some(syn::parse_quote!(for<#p>));
            Ok(WherePredicate::Type(bound))
        }
        _ => Err(syn::Error::new_spanned(
            predicate,
            "a bound naming the loan of a Storage component must be a type's bound without its own `for<..>`",
        )),
    }
}

pub fn expand(input: &DeriveInput, derive: Derive) -> syn::Result<TokenStream> {
    let name = &input.ident;
    let storage = matches!(derive, Derive::Storage);
    let Data::Struct(data) = &input.data else {
        return Err(syn::Error::new(name.span(), "Open can only be derived for a struct"));
    };
    let mut lifetimes = input.generics.lifetimes();
    let (Some(call), None) = (lifetimes.next(), lifetimes.next()) else {
        let message = if storage {
            "Storage requires one lifetime: the loan of what the component borrows"
        } else {
            "Open requires one lifetime: that of the handler's call the view lives for"
        };
        let span = input
            .generics
            .lifetimes()
            .nth(1)
            .map_or(input.generics.span(), Spanned::span);
        return Err(syn::Error::new(span, message));
    };
    let call = &call.lifetime;
    if storage {
        check_component(&input.generics)?;
    }
    let sdk = Ident::new(&format!("__yanet_sdk_open_for_{name}"), Span::mixed_site());
    let private = quote!(#sdk::__private);
    let prepared = format_ident!("{}Prepared", name);
    let vis = &input.vis;
    let p = Lifetime::new("'__p", Span::mixed_site());
    let a = Lifetime::new("'__a", Span::mixed_site());

    // Describing the prepared fields needs no opening bounds. Keep those on
    // the implementations, so generic views remain ordinary data types.
    let mut stored_generics = input.generics.clone();
    Rename { from: call, to: &p }.visit_generics_mut(&mut stored_generics);
    let (stored_impl, ty_generics, stored_where) = stored_generics.split_for_impl();
    let mut generics = stored_generics.clone();
    let outlives: Vec<WherePredicate> = generics
        .type_params()
        .map(|param| {
            let ident = &param.ident;
            syn::parse_quote!(#ident: #p)
        })
        .collect();
    generics.make_where_clause().predicates.extend(outlives);
    let mut bounds = Vec::new();
    for attr in input.attrs.iter().filter(|attr| attr.path().is_ident("open")) {
        attr.parse_nested_meta(|meta| {
            if !meta.path.is_ident("bound") {
                return Err(meta.error("Open supports only #[open(bound(...))]"));
            }
            let content;
            syn::parenthesized!(content in meta.input);
            bounds.extend(content.parse_terminated(WherePredicate::parse, Token![,])?);
            Ok(())
        })?;
    }
    for predicate in &bounds {
        let mut predicate = predicate.clone();
        Rename { from: call, to: &p }.visit_where_predicate_mut(&mut predicate);
        generics.make_where_clause().predicates.push(predicate);
    }
    let mut opened = input.generics.clone();
    Rename { from: call, to: &a }.visit_generics_mut(&mut opened);
    let (_, opened_generics, _) = opened.split_for_impl();
    let (view_impl_generics, view_generics, view_where) = input.generics.split_for_impl();

    if storage && !matches!(data.fields, Fields::Named(..)) {
        return Err(syn::Error::new_spanned(&data.fields, "Storage requires named fields"));
    }
    // The record's own parameters: the component's but the loan, with what
    // its implementation of `Record` requires.
    let mut record_generics = input.generics.clone();
    record_generics.params = record_generics.params.into_iter().skip(1).collect();
    let mut record_bounds = record_generics.clone();
    if storage {
        for predicate in &bounds {
            let predicate = record_bound(predicate, call, &p)?;
            record_bounds.make_where_clause().predicates.push(predicate);
        }
    }
    let record_ptr = Ident::new("record", Span::mixed_site());
    let record_cx = Ident::new("cx", Span::mixed_site());
    let mut record_fields = Vec::new();
    let mut preparations = Vec::new();
    let mut stored_fields = Vec::new();
    let mut opens = Vec::new();
    let mut claims = Vec::new();
    let mut bindings = Vec::new();
    for (index, field) in data.fields.iter().enumerate() {
        let docs: Vec<_> = field.attrs.iter().filter(|attr| attr.path().is_ident("doc")).collect();
        let object: Option<Type> = field
            .attrs
            .iter()
            .find(|attr| attr.path().is_ident("object"))
            .map(|attr| attr.parse_args::<Type>())
            .transpose()?;
        let mut ty = field.ty.clone();
        Rename { from: call, to: &p }.visit_type_mut(&mut ty);
        let span = field.ty.span();
        let binding = Ident::new(&format!("__field_{index}"), Span::mixed_site());
        let member = match &field.ident {
            Some(ident) => quote!(#ident),
            None => {
                let index = syn::Index::from(index);
                quote!(#index)
            }
        };
        let viewed = match &field.ident {
            Some(ident) => format!("`{name}::{ident}`"),
            None => format!("`{name}.{index}`"),
        };
        let dependencies = names(&field.ty, call);
        // A linked object is kept by its handle, an optional one by an
        // optional handle, a type of the call by what opens to it, and any
        // other value as it is, copied at each open.
        let handle = match &object {
            Some(object) => {
                let handle = quote_spanned!(span=> #private::ObjectRef<#p, #object>);
                let handle = if optional(&field.ty) {
                    quote_spanned!(span=> ::core::option::Option<#handle>)
                } else {
                    handle
                };
                Some((
                    handle,
                    format!("The handle on the linked object that opens to {viewed}."),
                ))
            }
            None if dependencies.found => Some((
                quote_spanned!(span=> <#ty as #private::View>::Prepared<#p>),
                format!("What opens to {viewed}."),
            )),
            None => None,
        };
        let field_vis = &field.vis;
        let prefix = field.ident.as_ref().map(|ident| quote!(#ident:));
        if storage {
            if let Some(span) = dependencies.self_type {
                return Err(syn::Error::new(
                    span,
                    "Self would refer to the generated record instead of the component; use an explicit field type",
                ));
            }
            if object.is_some() {
                return Err(syn::Error::new_spanned(
                    &field.ty,
                    "a component stores no object link; use Open for a view that links objects",
                ));
            }
            let field_ty = &field.ty;
            if dependencies.found {
                let stored = record_field(field_ty, call, &sdk)?;
                let doc = format!("What {viewed} borrows.");
                record_fields.push(quote!(#[doc = #doc] #field_vis #prefix #stored));
                // At the field, so that an unmet bound of the child's record
                // points there.
                preparations.push(
                    quote_spanned!(span=> #member: #private::Record::prepare(&raw const (*#record_ptr).#member, #record_cx)?),
                );
                let mut lent = field_ty.clone();
                Rename {
                    from: call,
                    to: &Lifetime::new("'static", span),
                }
                .visit_type_mut(&mut lent);
                bound_payloads(&lent, &sdk, &quote!(#sdk::AddressFree), &mut record_bounds);
            } else {
                let doc = format!("Copied to {viewed} at preparation.");
                record_fields.push(quote!(#[doc = #doc] #field_vis #prefix #field_ty));
                preparations.push(quote!(#member: (&raw const (*#record_ptr).#member).read()));
                record_bounds
                    .make_where_clause()
                    .predicates
                    .push(syn::parse_quote!(#field_ty: ::core::marker::Copy + #sdk::ShmLayout));
            }
        }
        let (stored, value, about) = match handle {
            Some((stored, about)) => {
                if object.is_none() {
                    bound_payloads(&ty, &sdk, &quote!(#sdk::ShmLayout), &mut generics);
                }
                claims.push(quote!(#private::Open::claims(&self.#member, claim);));
                (stored, quote!(unsafe { #private::Open::open(#binding) }), about)
            }
            None => {
                let bound: WherePredicate = syn::parse_quote!(#ty: ::core::marker::Copy);
                generics.make_where_clause().predicates.push(bound);
                (
                    quote!(#ty),
                    quote_spanned!(span=> *#binding),
                    format!("Copied to {viewed} at each call."),
                )
            }
        };
        let separator = (!docs.is_empty()).then(|| quote!(#[doc = ""]));
        stored_fields.push(quote!(#[doc = #about] #separator #(#docs)* #field_vis #prefix #stored));
        opens.push(quote!(#prefix #value));
        bindings.push(quote!(#member: #binding));
    }
    let (impl_generics, _, where_clause) = generics.split_for_impl();

    let component = storage.then(|| {
        let record = format_ident!("{}Storage", name);
        let record_doc = format!(
            "The record of [`{name}`]: what each of its fields borrows, and the values it copies, without placement. A parent places it, as in a `PerWorker` of it, whose handle prepares it to [`{prepared}`]."
        );
        let core = Ident::new(&format!("__yanet_core_open_for_{name}"), Span::mixed_site());
        let (_, record_args, record_declared) = record_generics.split_for_impl();
        let (record_impl, _, record_where) = record_bounds.split_for_impl();
        let record_where = record_where.into_iter().flat_map(|clause| &clause.predicates);
        let live = |lifetime: &Lifetime| {
            let mut generics = input.generics.clone();
            Rename { from: call, to: lifetime }.visit_generics_mut(&mut generics);
            let (_, args, _) = generics.split_for_impl();
            quote!(#name #args)
        };
        // At the component's name, which the conflict with a `Drop` impl
        // then points at.
        let drop_guard =
            quote_spanned!(name.span()=> impl #view_impl_generics __MustNotImplDrop for #name #view_generics #view_where {});
        let short = Lifetime::new("'__s", Span::mixed_site());
        let long = Lifetime::new("'__l", Span::mixed_site());
        let (live_long, live_short) = (live(&long), live(&short));
        // A function takes no defaults, and the record's parameters keep
        // theirs.
        let identity_params = record_generics.params.iter().cloned().map(|mut param| {
            match &mut param {
                GenericParam::Type(ty) => {
                    ty.eq_token = None;
                    ty.default = None;
                }
                GenericParam::Const(constant) => {
                    constant.eq_token = None;
                    constant.default = None;
                }
                GenericParam::Lifetime(..) => {}
            }
            param
        });

        // Preparation projects each field of the record through the raw
        // pointer and never references the record, a part of which a worker
        // of an older generation may still be writing.
        quote! {
            #[allow(non_snake_case)]
            extern crate core as #core;

            #[doc = #record_doc]
            #[derive(#sdk::ShmLayout)]
            #[repr(C)]
            #vis struct #record #record_generics #record_declared {
                #(#record_fields,)*
            }

            impl #view_impl_generics #sdk::Storage for #name #view_generics #view_where {
                type Record = #record #record_args;
            }

            // SAFETY: each borrowed field prepares by its own record's
            // implementation at the field's address, which reads only that
            // record's descriptors and copied values. Each copied field is
            // read from the record, which nothing writes after publication.
            // The prepared value claims what every borrowed field lends.
            unsafe impl #record_impl #private::Record for #record #record_args
            where
                #record #record_args: #sdk::ShmLayout,
                #(#record_where,)*
            {
                type Prepared<#p> = #prepared #ty_generics;

                #[inline]
                unsafe fn prepare<#p>(
                    #record_ptr: *const Self,
                    #record_cx: &impl #sdk::PrepareCx<#p>,
                ) -> ::core::result::Result<Self::Prepared<#p>, #sdk::Refusal> {
                    // SAFETY: the caller's contract, for each field of the
                    // record, as it is for the record.
                    ::core::result::Result::Ok(unsafe { #prepared { #(#preparations,)* } })
                }
            }

            // A component implementing `Drop` conflicts with this, so an
            // older generation's view never writes memory past its call.
            const _: () = {
                #[allow(dead_code)]
                trait __MustNotImplDrop {}
                #[allow(drop_bounds)]
                impl<__T> __MustNotImplDrop for __T where __T: #core::ops::Drop {}
                #drop_guard
            };

            // The component is covariant in its loan, as a view opened for a
            // call is shortened to the call.
            const _: () = {
                #[allow(dead_code)]
                fn __covariant<#short, #long: #short, #(#identity_params),*>(live: #live_long) -> #live_short {
                    live
                }
            };
        }
    });
    let doc = format!(
        "What [`{name}`] opens from: the value a prepare step makes and its context keeps, one field per field of the view."
    );
    let (body, construct) = match &data.fields {
        Fields::Named(_) => (
            quote!(#stored_where { #(#stored_fields,)* }),
            quote!(#name { #(#opens,)* }),
        ),
        _ => (
            quote!(( #(#stored_fields,)* ) #stored_where;),
            quote!(#name( #(#opens,)* )),
        ),
    };

    Ok(quote! {
        #[allow(non_snake_case)]
        extern crate yanet_sdk as #sdk;

        #component

        #[doc = #doc]
        #vis struct #prepared #stored_impl #body

        impl #view_impl_generics #private::View for #name #view_generics #view_where {
            type Prepared<#p> = #prepared #ty_generics where Self: #p;
        }

        // SAFETY: each field opens under its exclusive reborrow. Claims
        // report every worker-memory block those fields lend.
        unsafe impl #impl_generics #private::Open for #prepared #ty_generics #where_clause {
            type Opened<#a> = #name #opened_generics where Self: #a;

            #[inline(always)]
            unsafe fn open<#a>(&#a mut self) -> Self::Opened<#a> {
                let #prepared { #(#bindings,)* } = self;
                #construct
            }

            #[inline(always)]
            fn claims(&self, claim: &mut dyn ::core::ops::FnMut(usize, usize)) {
                #(#claims)*
            }
        }
    })
}
