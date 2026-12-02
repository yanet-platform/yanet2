//! `#[derive(Open)]`.

use proc_macro2::{Span, TokenStream};
use quote::{format_ident, quote, quote_spanned};
use syn::{Data, DeriveInput, Fields, GenericParam, Lifetime, LifetimeParam, spanned::Spanned};

pub fn expand(input: &DeriveInput) -> syn::Result<TokenStream> {
    let name = &input.ident;
    let Data::Struct(data) = &input.data else {
        return Err(syn::Error::new(name.span(), "Open can only be derived for a struct"));
    };
    if data.fields.is_empty() {
        return Err(syn::Error::new(
            name.span(),
            "Open requires at least one field; use `()` for an empty prepared value",
        ));
    }
    let sdk = format_ident!("__yanet_sdk_open_for_{}", name);
    let open = quote!(#sdk::__private::Open);
    let opened = format_ident!("{}Opened", name);
    let vis = &input.vis;
    let a = Lifetime::new("'__a", Span::call_site());

    // The opened struct takes the struct's parameters after its own lifetime,
    // each outliving it, as the borrow of the value does.
    let mut opened_generics = input.generics.clone();
    opened_generics
        .params
        .insert(0, GenericParam::Lifetime(LifetimeParam::new(a.clone())));
    let outlives: Vec<_> = input
        .generics
        .params
        .iter()
        .filter_map(|param| match param {
            GenericParam::Lifetime(param) => {
                let lifetime = &param.lifetime;
                Some(quote!(#lifetime: #a))
            }
            GenericParam::Type(param) => {
                let ident = &param.ident;
                Some(quote!(#ident: #a))
            }
            GenericParam::Const(_) => None,
        })
        .collect();

    let mut opened_fields = Vec::new();
    let mut opens = Vec::new();
    let mut claims = Vec::new();
    let mut bindings = Vec::new();
    let mut rw_bounds = Vec::new();
    for (index, field) in data.fields.iter().enumerate() {
        let rw = field.attrs.iter().any(|attr| attr.path().is_ident("rw"));
        let docs: Vec<_> = field.attrs.iter().filter(|attr| attr.path().is_ident("doc")).collect();
        let field_vis = &field.vis;
        let ty = &field.ty;
        let binding = format_ident!("__field_{}", index);
        let member = match &field.ident {
            Some(ident) => quote!(#ident),
            None => {
                let index = syn::Index::from(index);
                quote!(#index)
            }
        };
        let (opened_ty, value) = if rw {
            rw_bounds.push(quote_spanned! {ty.span()=> #ty: #open });
            claims.push(quote_spanned! {ty.span()=> #open::claims(&self.#member, claim); });
            (
                quote_spanned! {ty.span()=> <#ty as #open>::Opened<#a> },
                // The caller's contract holds for the field, which the value
                // lends once.
                quote!(unsafe { #open::open(#binding) }),
            )
        } else {
            (quote!(&#a #ty), quote!(&*#binding))
        };
        let prefix = field.ident.as_ref().map(|ident| quote!(#ident:));
        opened_fields.push(quote!(#(#docs)* #field_vis #prefix #opened_ty));
        opens.push(quote!(#prefix #value));
        bindings.push(quote!(#member: #binding));
    }

    let (impl_generics, ty_generics, where_clause) = input.generics.split_for_impl();
    let (_, opened_ty_generics, _) = opened_generics.split_for_impl();
    let mut impl_where = where_clause.cloned().unwrap_or_else(|| syn::parse_quote!(where));
    impl_where.predicates.extend(
        rw_bounds
            .iter()
            .map(|bound| -> syn::WherePredicate { syn::parse_quote!(#bound) }),
    );
    let mut opened_where = impl_where.clone();
    opened_where.predicates.extend(
        outlives
            .iter()
            .map(|bound| -> syn::WherePredicate { syn::parse_quote!(#bound) }),
    );
    let opened_params = &opened_generics.params;
    let doc = format!("[`{name}`] opened for a handler call: each `#[rw]` field opened, the others shared.");
    let (body, construct) = match &data.fields {
        Fields::Named(_) => (
            quote!(#opened_where { #(#opened_fields,)* }),
            quote!(#opened { #(#opens,)* }),
        ),
        _ => (
            quote!(( #(#opened_fields,)* ) #opened_where;),
            quote!(#opened( #(#opens,)* )),
        ),
    };

    Ok(quote! {
        #[allow(non_snake_case)]
        extern crate yanet_sdk as #sdk;

        #[doc = #doc]
        #vis struct #opened<#opened_params> #body

        // SAFETY: the value lends the blocks its `#[rw]` fields lend, each
        // claimed through its own implementation, and its other fields
        // shared; the opened value borrows the value for `'__a`.
        unsafe impl #impl_generics #open for #name #ty_generics #impl_where {
            type Opened<#a> = #opened #opened_ty_generics where Self: #a;

            #[inline(always)]
            unsafe fn open<#a>(&#a mut self) -> Self::Opened<#a> {
                let Self { #(#bindings,)* } = self;
                #construct
            }

            #[inline(always)]
            fn claims(&self, claim: &mut dyn ::core::ops::FnMut(usize, usize)) {
                #(#claims)*
            }
        }
    })
}
